// Copyright 2018 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/gorilla/websocket"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	StreamModeService = 0x10 + iota
	StreamModeEntrant
	StreamModeGameServer
	StreamModeMatchmaking
	StreamModeGuildGroup
	StreamModeMatchmaker
)

const (
	StreamLabelMatchService      = "matchservice"
	StreamLabelLoginService      = "loginservice"
	StreamLabelGameServerService = "serverservice"
)

var (
	ErrSessionQueueFull = errors.New("session outgoing queue full")

	featurePattern   = regexp.MustCompile(`^[a-z0-9_]+$`)
	discordIDPattern = regexp.MustCompile(`^[0-9]+$`)
	regionPattern    = regexp.MustCompile(`^[-A-Za-z0-9_]+$`)
	guildPattern     = regexp.MustCompile(`^([0-9]+|any)$`)
	tagsPattern      = regexp.MustCompile(`^[-.A-Za-z0-9_:]+$`)
)

type (
	sessionWS struct {
		sync.Mutex
		logger     *zap.Logger
		config     Config
		id         uuid.UUID
		format     SessionFormat
		userID     uuid.UUID
		username   *atomic.String
		vars       map[string]string
		expiry     int64
		clientIP   string
		clientPort string
		lang       string

		ctx         context.Context
		ctxCancelFn context.CancelFunc

		protojsonMarshaler   *protojson.MarshalOptions
		protojsonUnmarshaler *protojson.UnmarshalOptions
		wsMessageType        int
		pingPeriodDuration   time.Duration
		pongWaitDuration     time.Duration
		writeWaitDuration    time.Duration

		sessionRegistry SessionRegistry
		statusRegistry  StatusRegistry
		matchmaker      Matchmaker
		tracker         Tracker
		metrics         Metrics
		pipeline        *Pipeline
		runtime         *Runtime

		stopped                bool
		statusTracked          atomic.Bool // the login tracked this session's status presence (the user is online through it)
		conn                   *websocket.Conn
		receivedMessageCounter int
		pingTimer              *time.Timer
		pingTimerCAS           *atomic.Uint32
		outgoingCh             chan []byte
		closeMu                sync.Mutex

		storageIndex StorageIndex
		evrPipeline  *EvrPipeline

		inboundLimiter *inboundRateLimiter // per-session inbound message flood limiter (SEC-2); nil = disabled

		sendEvrHook func(messages []evr.Message) // nil in production; set by tests to capture SendEvr calls
	}

	// Keys used for storing/retrieving user information in the context of a request after authentication.
	ctxSessionParametersKey struct{} // The Session Parameters
	ctxLoggedInAtKey        struct{} // The time the user logged in
)

// resolveSessionClientIP is the blocking mode: it returns the client address a
// new session runs as.
//
// CF-Connecting-IP is request data any client can set. It is honoured only
// when the TCP peer (request.RemoteAddr, which the client does not choose) is
// inside a published Cloudflare range; otherwise clientIP is returned as is.
// The peer is compared, not the X-Forwarded-For value that
// extractClientAddressFromRequest may have put in clientIP, because that value
// is itself client-supplied. A header from a Cloudflare peer must still parse
// as an IP address. With no range list available nothing is trusted.
func resolveSessionClientIP(logger *zap.Logger, request *http.Request, clientIP string, ranges *CloudflareRanges) string {
	v := judgeCFConnectingIP(request, ranges)
	if v.trusted {
		return v.addr
	}
	if v.raw == "" || v.reason == "blank_header" {
		return clientIP
	}
	logger.Debug("Ignoring CF-Connecting-IP header",
		zap.String("reason", v.reason), zap.String("cf_connecting_ip", v.raw),
		zap.String("remote_addr", request.RemoteAddr), zap.String("client_ip", clientIP))
	return clientIP
}

// cfHeaderVerdict is the trust decision for one request's CF-Connecting-IP header.
type cfHeaderVerdict struct {
	raw     string // the header as sent; "" when absent
	addr    string // when trusted, the address the header names
	trusted bool
	// reason says why a present header is not trusted: blank_header,
	// peer_unparseable, no_range_list, peer_not_cloudflare or malformed_header.
	reason string
	peer   string // the TCP peer's address, or RemoteAddr as sent if it does not parse
}

// judgeCFConnectingIP applies the trust rule shared by both modes. The header is
// trusted only when the TCP peer (request.RemoteAddr, which the client does not
// choose) is inside a published Cloudflare range and the header parses as an IP
// address. The peer is what is compared, not the X-Forwarded-For value that
// extractClientAddressFromRequest may have put in clientIP.
func judgeCFConnectingIP(request *http.Request, ranges *CloudflareRanges) cfHeaderVerdict {
	raw := request.Header.Get("CF-Connecting-IP")
	v := cfHeaderVerdict{raw: raw, peer: request.RemoteAddr}
	peer, peerErr := peerAddrFromRemoteAddr(request.RemoteAddr)
	if peerErr == nil {
		v.peer = peer.String()
	}
	if raw == "" {
		return v
	}
	header := strings.TrimSpace(raw)
	if header == "" {
		v.reason = "blank_header"
		return v
	}
	if peerErr != nil {
		v.reason = "peer_unparseable"
		return v
	}
	if !ranges.Contains(peer) {
		v.reason = "peer_not_cloudflare"
		if !ranges.loaded() {
			v.reason = "no_range_list"
		}
		return v
	}
	addr, err := netip.ParseAddr(header)
	if err != nil {
		v.reason = "malformed_header"
		return v
	}
	v.trusted = true
	v.addr = addr.Unmap().WithZone("").String()
	return v
}

// resolveSessionClientIPLogOnly is the log/warn mode. The address is the one
// origin/main resolves: any non-empty CF-Connecting-IP header replaces it, from
// any peer, so this mode changes no session's address. Wherever blocking would
// ignore the header, it logs a WARN, bounded by limit.
func resolveSessionClientIPLogOnly(logger *zap.Logger, request *http.Request, clientIP string, ranges *CloudflareRanges, limit *cfHeaderWarnLimiter) string {
	v := judgeCFConnectingIP(request, ranges)
	if v.raw == "" {
		return clientIP
	}
	if !v.trusted {
		warnCFConnectingIPIgnored(logger, limit, v, clientIP)
	}
	return v.raw
}

// warnCFConnectingIPIgnored logs the WARN for one ignored header, if the limiter
// admits it for this peer in this interval.
func warnCFConnectingIPIgnored(logger *zap.Logger, limit *cfHeaderWarnLimiter, v cfHeaderVerdict, clientIP string) {
	ok, suppressed := limit.allow(v.peer, time.Now())
	if !ok {
		return
	}
	fields := []zap.Field{
		zap.String("peer", v.peer),
		zap.String("cf_connecting_ip", truncateRuneSafe(v.raw, 64)),
		zap.String("reason", v.reason),
		zap.String("client_ip_if_blocking", clientIP),
	}
	if suppressed > 0 {
		fields = append(fields, zap.Int("suppressed_previous_interval", suppressed))
	}
	logger.Warn("CF-Connecting-IP would be ignored in blocking mode; log/warn mode still uses it", fields...)
}

// resolveSessionClientIPFromSettings returns the client address a new session runs
// as, under the mode the service settings select. The setting is read per session,
// so a change applies to the next connection with no restart.
func resolveSessionClientIPFromSettings(logger *zap.Logger, request *http.Request, clientIP string, ranges *CloudflareRanges, limit *cfHeaderWarnLimiter) string {
	if ServiceSettings().CFConnectingIPBlocking {
		return resolveSessionClientIP(logger, request, clientIP, ranges)
	}
	return resolveSessionClientIPLogOnly(logger, request, clientIP, ranges, limit)
}

// peerAddrFromRemoteAddr parses an http.Request.RemoteAddr ("host:port" or a bare host).
func peerAddrFromRemoteAddr(remoteAddr string) (netip.Addr, error) {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	addr, err := netip.ParseAddr(remoteAddr)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap().WithZone(""), nil
}

func NewSessionWS(logger *zap.Logger, config Config, format SessionFormat, sessionID, userID uuid.UUID, username string, vars map[string]string, expiry int64, clientIP, clientPort, lang string, protojsonMarshaler *protojson.MarshalOptions, protojsonUnmarshaler *protojson.UnmarshalOptions, conn *websocket.Conn, sessionRegistry SessionRegistry, statusRegistry StatusRegistry, matchmaker Matchmaker, tracker Tracker, metrics Metrics, pipeline *Pipeline, evrPipeline *EvrPipeline, runtime *Runtime, request http.Request, storageIndex StorageIndex) Session {
	logger = logger.With(zap.String("sid", sessionID.String()))

	if !userID.IsNil() {
		logger = logger.With(zap.String("uid", userID.String()))
	}
	if username != "" {
		logger = logger.With(zap.String("username", username))
	}

	var cloudflareRanges *CloudflareRanges
	if evrPipeline != nil {
		cloudflareRanges = evrPipeline.cloudflareRanges
	}
	clientIP = resolveSessionClientIPFromSettings(logger, &request, clientIP, cloudflareRanges, cloudflareHeaderWarns)

	// Logged after resolution so the line carries the address the session runs as.
	logger.Info("New WebSocket session connected", zap.String("request_uri", request.URL.Path), zap.String("query", request.URL.RawQuery), zap.Uint8("format", uint8(format)), zap.String("client_ip", clientIP), zap.String("client_port", clientPort))

	ctx, ctxCancelFn := context.WithCancel(context.Background())

	ctx = context.WithValue(ctx, ctxVarsKey{}, vars)     // apiServer compatibility
	ctx = context.WithValue(ctx, ctxExpiryKey{}, expiry) // apiServer compatibility

	ctx = context.WithValue(ctx, ctxLoggedInAtKey{}, time.Now().UTC())
	// Add the URL parameters to the context
	urlParams := make(map[string][]string, len(request.URL.Query()))
	maps.Copy(urlParams, request.URL.Query())

	ign := parseUserQueryFunc(&request, "ign", 20, nil)

	if ign == "randomize" {
		ign = RandomDisplayName()
	}

	// Parse the geo precision value
	geoPrecision := 8
	if s := parseUserQueryFunc(&request, "geo_precision", 2, nil); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil {
			logger.Warn("Failed to parse geo precision", zap.Error(err), zap.String("geo_precision", parseUserQueryFunc(&request, "geo_precision", 2, nil)))
		} else {
			if v < 0 {
				v = 0
			}
			if v > 12 {
				v = 12
			}
			geoPrecision = v
		}
	}

	discordID := parseUserQueryFunc(&request, "discordid", 20, discordIDPattern)
	if v := parseUserQueryFunc(&request, "discord_id", 20, discordIDPattern); v != "" {
		discordID = v
	}

	params := SessionParameters{
		node:                    pipeline.node,
		authDiscordID:           discordID,
		authPassword:            parseUserQueryFunc(&request, "password", 32, nil),
		userDisplayNameOverride: ign,

		disableEncryption: parseUserQueryFunc(&request, "disable_encryption", 5, nil) == "true",
		disableMAC:        parseUserQueryFunc(&request, "disable_mac", 5, nil) == "true",

		externalServerAddr: parseUserQueryFunc(&request, "serveraddr", 64, nil),
		geoHashPrecision:   geoPrecision,
		isVPN:              evrPipeline.ipInfoCache.IsVPN(clientIP),

		isGlobalDeveloper:    false,
		isGlobalOperator:     false,
		supportedFeatures:    parseUserQueryCommaDelimited(&request, "features", 32, featurePattern),
		requiredFeatures:     parseUserQueryCommaDelimited(&request, "requires", 32, featurePattern),
		serverTags:           parseUserQueryCommaDelimited(&request, "tags", 32, tagsPattern),
		serverGuilds:         parseUserQueryCommaDelimited(&request, "guilds", 32, guildPattern),
		serverRegions:        parseUserQueryCommaDelimited(&request, "regions", 32, regionPattern),
		defaultRegion:        parseUserQueryFunc(&request, "default_region", 32, regionPattern),
		relayOutgoing:        parseUserQueryFunc(&request, "verbose", 5, nil) == "true",
		enableAllRemoteLogs:  parseUserQueryFunc(&request, "debug", 5, nil) == "true",
		urlParameters:        urlParams,
		lastMatchmakingError: atomic.NewError(nil),
		guildGroups:          make(map[string]*GuildGroup),
		isIGPOpen:            atomic.NewBool(false),
		loginSession:         nil,
		lobbySession:         nil,
		serverSession:        nil,
		earlyQuitConfig:      atomic.NewPointer[EarlyQuitPlayerState](nil),
		isGoldNameTag:        atomic.NewBool(false),
		isAmbassadorMatch:    atomic.NewBool(false),
		latencyHistory:       atomic.NewPointer(NewLatencyHistory()),
		unreachableServers:   atomic.NewPointer(NewUnreachableServers()),
		MatchLifecycle:       NewPlayerMatchLifecycle(logger),
	}

	ctx = context.WithValue(ctx, ctxSessionParametersKey{}, atomic.NewPointer(&params))

	for _, f := range params.requiredFeatures {
		if !slices.Contains(params.supportedFeatures, f) {
			params.supportedFeatures = append(params.supportedFeatures, f)
		}
	}
	slices.Sort(params.supportedFeatures)

	wsMessageType := websocket.TextMessage
	if format == SessionFormatProtobuf || format == SessionFormatEVR {
		wsMessageType = websocket.BinaryMessage
	}

	// Authenticate via Bearer JWT token (device auth flow).
	// The token contains uid (user ID) and optionally did (discord ID) in vars.
	if auth := request.Header.Get("Authorization"); userID.IsNil() && strings.HasPrefix(auth, "Bearer ") {
		tokenStr := auth[len("Bearer "):]
		if tokenUserID, tokenUsername, tokenVars, tokenExp, tokenId, _, ok := parseToken([]byte(config.GetSession().EncryptionKey), tokenStr); ok {
			if !tokenUserID.IsNil() && tokenExp > time.Now().UTC().Unix() {
				// Check if this is a refresh token (not valid for session auth)
				if tokenVars["refresh"] != "true" {
					userID = tokenUserID
					username = tokenUsername
					vars = tokenVars
					expiry = tokenExp
					params.IsWebsocketAuthenticated = true
					logger.Info("Authenticated via Bearer token", zap.String("uid", userID.String()), zap.String("username", username))

					// Build profile from account
					account, err := GetAccount(ctx, logger, pipeline.db, statusRegistry, userID)
					if err == nil && account != nil {
						username = account.User.Username
						params.profile, _ = BuildEVRProfileFromAccount(account)
					}

					// Cache discord ID mapping if present in token vars
					if did, ok := tokenVars["did"]; ok && did != "" {
						params.authDiscordID = did
					}

					_ = tokenId // Session cache not available here; JWT signature is sufficient
				}
			}
		}
	}

	// Authenticate the user if a Discord ID is provided (legacy query param auth).
	if userID.IsNil() && params.authDiscordID != "" {

		if userIDStr := evrPipeline.discordCache.DiscordIDToUserID(params.authDiscordID); userIDStr == "" {
			logger.Warn("Failed to get user ID by Discord ID", zap.String("discord_id", params.authDiscordID))
		} else if passwd := params.authPassword; passwd != "" {
			if len(passwd) > 32 {
				passwd = passwd[:32]
			}

			account, err := GetAccount(ctx, logger, pipeline.db, statusRegistry, uuid.FromStringOrNil(userIDStr))
			if err != nil {
				logger.Warn("Failed to get account by Discord ID", zap.Error(err))
			} else if account == nil {
				logger.Warn("Account not found by Discord ID")
			} else {
				userIDStr, err := AuthenticateUsername(ctx, logger, pipeline.db, account.User.Username, passwd)
				if err != nil {
					logger.Warn("Failed to authenticate user by Discord ID", zap.Error(err), zap.String("discord_id", params.authDiscordID))

				} else {
					// Once the user has been authenticated with a deviceID, their password will be set.

					username = account.User.Username
					userID = uuid.FromStringOrNil(userIDStr)
					params.IsWebsocketAuthenticated = true
					params.profile, err = BuildEVRProfileFromAccount(account)
					if err != nil {
						logger.Warn("Failed to build profile from account", zap.Error(err))
					}
				}
			}
		}
	}

	return &sessionWS{
		logger:      logger,
		config:      config,
		id:          sessionID,
		format:      format,
		userID:      userID,
		username:    atomic.NewString(username),
		vars:        vars,
		expiry:      expiry,
		clientIP:    clientIP,
		clientPort:  clientPort,
		lang:        lang,
		ctx:         ctx,
		ctxCancelFn: ctxCancelFn,

		protojsonMarshaler:   protojsonMarshaler,
		protojsonUnmarshaler: protojsonUnmarshaler,

		wsMessageType:      wsMessageType,
		pingPeriodDuration: time.Duration(config.GetSocket().PingPeriodMs) * time.Millisecond,
		pongWaitDuration:   time.Duration(config.GetSocket().PongWaitMs) * time.Millisecond,
		writeWaitDuration:  time.Duration(config.GetSocket().WriteWaitMs) * time.Millisecond,

		sessionRegistry: sessionRegistry,
		statusRegistry:  statusRegistry,
		matchmaker:      matchmaker,
		tracker:         tracker,
		metrics:         metrics,
		pipeline:        pipeline,
		runtime:         runtime,
		evrPipeline:     evrPipeline,
		storageIndex:    storageIndex,

		inboundLimiter: newInboundRateLimiter(config.GetSocket().InboundMessageRateLimitPerSec, config.GetSocket().InboundMessageRateLimitBurst),

		stopped:                false,
		conn:                   conn,
		receivedMessageCounter: config.GetSocket().PingBackoffThreshold,
		pingTimer:              time.NewTimer(time.Duration(config.GetSocket().PingPeriodMs) * time.Millisecond),
		pingTimerCAS:           atomic.NewUint32(1),
		outgoingCh:             make(chan []byte, config.GetSocket().OutgoingQueueSize),
	}
}

func (s *sessionWS) Logger() *zap.Logger {
	return s.logger
}

func (s *sessionWS) ID() uuid.UUID {
	return s.id
}

func (s *sessionWS) UserID() uuid.UUID {
	return s.userID
}

func (s *sessionWS) ClientIP() string {
	return s.clientIP
}

func (s *sessionWS) ClientPort() string {
	return s.clientPort
}

func (s *sessionWS) Lang() string {
	return s.lang
}

func (s *sessionWS) Context() context.Context {
	return s.ctx
}

func (s *sessionWS) Username() string {
	return s.username.Load()
}

func (s *sessionWS) SetUsername(username string) {
	s.username.Store(username)
}

func (s *sessionWS) Vars() map[string]string {
	return s.vars
}

func (s *sessionWS) Expiry() int64 {
	return s.expiry
}

func (s *sessionWS) Consume() {
	// Fire an event for session start.
	if fn := s.runtime.EventSessionStart(); fn != nil {
		fn(s.userID.String(), s.username.Load(), s.vars, s.expiry, s.id.String(), s.clientIP, s.clientPort, s.lang, time.Now().UTC().Unix())
	}

	s.conn.SetReadLimit(s.config.GetSocket().MaxMessageSizeBytes)
	if err := s.conn.SetReadDeadline(time.Now().Add(s.pongWaitDuration)); err != nil {
		s.logger.Warn("Failed to set initial read deadline", zap.Error(err))
		go s.Close("failed to set initial read deadline", runtime.PresenceReasonDisconnect)
		return
	}
	s.conn.SetPongHandler(func(string) error {
		s.maybeResetPingTimer()
		return nil
	})

	// Start a routine to process outbound messages.
	go s.processOutgoing()

	var reason string
	var data []byte

	isDebug := s.logger.Core().Enabled(zap.DebugLevel)

IncomingLoop:
	for {

		messageType, data, err := s.conn.ReadMessage()
		if err != nil {
			// Ignore "normal" WebSocket errors.
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				// Ignore underlying connection being shut down while read is waiting for data.
				var opErr *net.OpError
				if !errors.As(err, &opErr) || opErr.Error() != net.ErrClosed.Error() {
					if s.format != SessionFormatEVR {
						// EchoVR does not cleanly close connections.
						s.logger.Debug("Error reading message from client", zap.Error(err))
					}
					reason = err.Error()
				}
			}
			break
		}
		start := time.Now()
		if messageType != s.wsMessageType {
			// Expected text but received binary, or expected binary but received text.
			// Disconnect client if it attempts to use this kind of mixed protocol mode.
			s.logger.Debug("Received unexpected WebSocket message type", zap.Int("expected", s.wsMessageType), zap.Int("actual", messageType))
			reason = "received unexpected WebSocket message type"
			break
		}

		s.receivedMessageCounter--
		if s.receivedMessageCounter <= 0 {
			s.receivedMessageCounter = s.config.GetSocket().PingBackoffThreshold
			if !s.maybeResetPingTimer() {
				// Problems resetting the ping timer indicate an error so we need to close the loop.
				reason = "error updating ping timer"
				break
			}
		}

		if s.format == SessionFormatEVR {
			// EchoVR messages do not map directly onto nakama messages.

			// Reject payloads that don't start with the EVR message marker before
			// allocating anything — prevents log floods and GC pressure from bad clients.
			if !bytes.HasPrefix(data, evr.MessageMarker) || len(data) > evr.MaxPacketLength {
				s.logger.Debug("Received malformed payload (no marker)", zap.Int("len", len(data)))
				reason = "received malformed payload"
				break
			}

			requests, err := evr.ParsePacket(data)
			if err != nil {
				if errors.Is(err, evr.ErrSymbolNotFound) {
					s.logger.Debug("Received unknown message", zap.Error(err))
					continue
				}
				// If the payload is malformed the client is incompatible or misbehaving, either way disconnect it now.
				s.logger.Debug("Received malformed payload", zap.Error(err))
				reason = "received malformed payload"
				break
			}
			// Send to the Evr pipeline for routing/processing.

			for _, request := range requests {
				logger := s.logger.With(zap.String("request_type", fmt.Sprintf("%T", request)))
				if isDebug { // remove extra heavy reflection processing
					logger = logger.With(zap.String("request", fmt.Sprintf("%s", request)))
					logger.Debug("Received message")
				}
				if request == nil {
					continue
				}

				// Per-session inbound rate limit (SEC-2): drop messages that
				// exceed the token bucket before they reach a handler, so a
				// single socket cannot flood cheap-request/expensive-handler
				// pairs (e.g. ConfigRequest -> storage read). Dropping is
				// audited (never silent): increment a counter per drop and warn
				// (throttled) with what was dropped.
				if !s.inboundLimiter.allow() {
					s.metrics.CustomCounter("socket_inbound_ratelimited_dropped", nil, 1)
					if s.inboundLimiter.logDue(time.Now().UnixNano(), int64(time.Second)) {
						s.logger.Warn("inbound message rate limit exceeded; dropping messages",
							zap.String("client_ip", s.clientIP),
							zap.String("request_type", fmt.Sprintf("%T", request)),
							zap.Int64("dropped_total", s.inboundLimiter.droppedTotal()))
					}
					continue
				}

				if !s.evrPipeline.ProcessRequestEVR(logger, s, request) {
					reason = "error processing message"
					break IncomingLoop
				}
			}
		} else {
			request := &rtapi.Envelope{}
			switch s.format {
			case SessionFormatProtobuf:
				err = proto.Unmarshal(data, request)
			case SessionFormatJson:
				fallthrough
			default:
				err = s.protojsonUnmarshaler.Unmarshal(data, request)
			}
			if err != nil {
				// If the payload is malformed the client is incompatible or misbehaving, either way disconnect it now.
				s.logger.Debug("Received malformed payload", zap.Int("len", len(data)), zap.Error(err))
				reason = "received malformed payload"
				break
			}

			switch request.Cid {
			case "":
				if !s.pipeline.ProcessRequest(s.logger, s, request) {
					reason = "error processing message"
					break IncomingLoop
				}
			default:
				requestLogger := s.logger.With(zap.String("cid", request.Cid))
				if !s.pipeline.ProcessRequest(requestLogger, s, request) {
					reason = "error processing message"
					break IncomingLoop
				}
			}
		}
		// Update incoming message metrics.
		s.metrics.Message(int64(len(data)), false)
		s.metrics.CustomTimer("socket_incoming_message_processing_time", nil, time.Millisecond*time.Since(start))
	}

	if reason != "" {
		// Update incoming message metrics.
		s.metrics.Message(int64(len(data)), true)
	}

	s.Close(reason, runtime.PresenceReasonDisconnect)
}

func (s *sessionWS) maybeResetPingTimer() bool {
	// If there's already a reset in progress there's no need to wait.
	if !s.pingTimerCAS.CompareAndSwap(1, 0) {
		return true
	}
	defer s.pingTimerCAS.CompareAndSwap(0, 1)

	s.Lock()
	if s.stopped {
		s.Unlock()
		return false
	}
	// CAS ensures concurrency is not a problem here.
	if !s.pingTimer.Stop() {
		select {
		case <-s.pingTimer.C:
		default:
		}
	}
	s.pingTimer.Reset(s.pingPeriodDuration)
	err := s.conn.SetReadDeadline(time.Now().Add(s.pongWaitDuration))
	s.Unlock()
	if err != nil {
		s.logger.Warn("Failed to set read deadline", zap.Error(err))
		s.Close("failed to set read deadline", runtime.PresenceReasonDisconnect)
		return false
	}
	return true
}

func (s *sessionWS) processOutgoing() {
	var reason string
	s.Lock()
	ctx := s.ctx
	s.Unlock()
OutgoingLoop:
	for {
		select {
		case <-ctx.Done():
			// Session is closing, close the outgoing process routine.
			break OutgoingLoop
		case <-s.pingTimer.C:
			// Periodically send pings.
			if msg, ok := s.pingNow(); !ok {
				// If ping fails the session will be stopped, clean up the loop.
				reason = msg
				break OutgoingLoop
			}
		case payload := <-s.outgoingCh:
			s.Lock()
			if s.stopped {
				// The connection may have stopped between the payload being queued on the outgoing channel and reaching here.
				// If that's the case then abort outgoing processing at this point and exit.
				s.Unlock()
				break OutgoingLoop
			}

			// Process the outgoing message queue.
			if err := s.conn.SetWriteDeadline(time.Now().Add(s.writeWaitDuration)); err != nil {
				s.Unlock()
				s.logger.Warn("Failed to set write deadline", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}

			// Batch: open a single WebSocket writer and drain all pending messages into it.
			// Only EVR sessions support concatenating multiple messages in one frame;
			// JSON and protobuf formats require one message per WebSocket frame.
			w, err := s.conn.NextWriter(s.wsMessageType)
			if err != nil {
				s.Unlock()
				s.logger.Warn("Could not get WebSocket writer", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}
			bytesSent := int64(len(payload))
			if _, err = w.Write(payload); err != nil {
				_ = w.Close()
				s.Unlock()
				s.logger.Warn("Could not write message", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}
			// Drain any additional pending messages into the same frame.
			// Only safe for EVR binary protocol which supports concatenated packets.
			// Use non-blocking select to avoid racing on len(outgoingCh).
			if s.format == SessionFormatEVR {
			drainLoop:
				for {
					select {
					case additional := <-s.outgoingCh:
						if _, err = w.Write(additional); err != nil {
							break drainLoop
						}
						bytesSent += int64(len(additional))
					default:
						break drainLoop
					}
				}
			}
			if err != nil {
				_ = w.Close()
				s.Unlock()
				s.logger.Warn("Could not write batched message", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}
			if err = w.Close(); err != nil {
				s.Unlock()
				s.logger.Warn("Could not close WebSocket writer", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}
			s.Unlock()

			// Update outgoing message metrics.
			s.metrics.MessageBytesSent(bytesSent)
		}
	}
	s.Close(reason, runtime.PresenceReasonDisconnect)
}

func (s *sessionWS) pingNow() (string, bool) {
	s.Lock()
	if s.stopped {
		s.Unlock()
		return "", false
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.writeWaitDuration)); err != nil {
		s.Unlock()
		s.logger.Warn("Could not set write deadline to ping", zap.Error(err))
		return err.Error(), false
	}
	err := s.conn.WriteMessage(websocket.PingMessage, []byte{})
	s.Unlock()
	if err != nil {
		s.logger.Warn("Could not send ping", zap.Error(err))
		return err.Error(), false
	}

	return "", true
}

func (s *sessionWS) Format() SessionFormat {
	return s.format
}

var unrequireBytes, _ = evr.Marshal(evr.NewSTcpConnectionUnrequireEvent())

func (s *sessionWS) SendEvrUnrequire(messages ...evr.Message) error {
	err := s.SendEvr(messages...)
	if err != nil {
		return err
	}
	return s.SendBytes(unrequireBytes, true)
}

// SendEvr sends messages to the client in the EchoVR format.
// Multiple messages are marshaled into a single payload to reduce WebSocket writes.
func (s *sessionWS) SendEvr(messages ...evr.Message) error {
	if s.sendEvrHook != nil {
		s.sendEvrHook(messages)
	}

	isDebug := s.logger.Core().Enabled(zap.DebugLevel)

	// Filter nil messages and log in debug mode.
	filtered := make([]evr.Message, 0, len(messages))
	for _, message := range messages {
		if message == nil {
			continue
		}
		if isDebug {
			s.logger.Debug(fmt.Sprintf("Sending %T message", message), zap.String("message", fmt.Sprintf("%s", message)))
		}
		filtered = append(filtered, message)
	}
	if len(filtered) == 0 {
		return nil
	}

	// Marshal all messages into a single payload.
	payload, err := evr.Marshal(filtered...)
	if err != nil {
		s.logger.Error("Could not marshal messages", zap.Error(err))
		s.Close("could not marshal message", runtime.PresenceReasonDisconnect)
		return err
	}

	if err := s.SendBytes(payload, true); err != nil {
		s.logger.Error("Could not send messages", zap.Error(err))
		s.Close("could not send message", runtime.PresenceReasonDisconnect)
		return err
	}

	return nil
}

func (s *sessionWS) Send(envelope *rtapi.Envelope, reliable bool) error {
	var payload []byte
	var err error
	switch s.format {
	case SessionFormatEVR:
		messages, err := ProcessOutgoing(s.logger, s, envelope)
		if err != nil {
			return fmt.Errorf("could not process outgoing message: %w", err)
		}
		return s.SendEvr(messages...)
	case SessionFormatProtobuf:
		payload, err = proto.Marshal(envelope)
	case SessionFormatJson:
		fallthrough
	default:
		payload, err = s.protojsonMarshaler.Marshal(envelope)
	}
	if err != nil {
		s.logger.Warn("Could not marshal envelope", zap.Error(err))
		return err
	}

	if s.logger.Core().Enabled(zap.DebugLevel) {
		switch envelope.Message.(type) {
		case *rtapi.Envelope_Error:
			s.logger.Debug("Sending error message", zap.Binary("payload", payload))
		default:
			s.logger.Debug(fmt.Sprintf("Sending %T message", envelope.Message), zap.Any("envelope", envelope))
		}
	}

	return s.SendBytes(payload, reliable)
}

func (s *sessionWS) SendBytes(payload []byte, reliable bool) error {
	// Attempt to queue messages and observe failures.
	select {
	case s.outgoingCh <- payload:
		return nil
	default:
		// The outgoing queue is full, likely because the remote client can't keep up.
		// Terminate the connection immediately because the only alternative that doesn't block the server is
		// to start dropping messages, which might cause unexpected behaviour.
		s.logger.Warn("Could not write message, session outgoing queue full")
		// Close in a goroutine as the method can block
		go s.Close(ErrSessionQueueFull.Error(), runtime.PresenceReasonDisconnect)
		return ErrSessionQueueFull
	}
}

// friendsOffline has the user's friends told they are offline, if this session was what put them
// online. Close runs it; it only starts a timer, so it cannot hold the teardown up.
func (s *sessionWS) friendsOffline() {
	if s.evrPipeline == nil || !s.statusTracked.Swap(false) {
		return
	}
	s.evrPipeline.friendPresenceOffline(context.Background(), s.logger, s.userID)
}

func (s *sessionWS) CloseLock() {
	s.closeMu.Lock()
}

func (s *sessionWS) CloseUnlock() {
	s.closeMu.Unlock()
}

// Close ends the session. The first caller wins (s.stopped), so the reason
// logged and sent to EventSessionEnd is the first caller's; later calls return
// without effect. An empty msg means the client closed the socket.
func (s *sessionWS) Close(msg string, reason runtime.PresenceReason, envelopes ...*rtapi.Envelope) {
	s.CloseLock()
	// Cancel any ongoing operations tied to this session.
	s.ctxCancelFn()
	s.CloseUnlock()

	s.Lock()
	if s.stopped {
		s.Unlock()
		return
	}
	s.stopped = true
	s.Unlock()

	isDebug := s.logger.Core().Enabled(zap.DebugLevel)
	if isDebug {
		//s.logger.Debug("Cleaning up closed client connection")
	}

	// When connection close originates internally in the session, ensure cleanup of external resources and references.
	if err := s.matchmaker.RemoveSessionAll(s.id.String()); err != nil {
		s.logger.Warn("Failed to remove all matchmaking tickets", zap.Error(err))
	}
	if isDebug {
		//s.logger.Info("Cleaned up closed connection matchmaker")
	}
	s.tracker.UntrackAll(s.id, reason)
	if isDebug {
		//s.logger.Info("Cleaned up closed connection tracker")
	}
	s.statusRegistry.UnfollowAll(s.id)
	if isDebug {
		//s.logger.Info("Cleaned up closed connection status registry")
	}
	s.friendsOffline()
	s.sessionRegistry.Remove(s.id)
	if isDebug {
		// s.logger.Info("Cleaned up closed connection session registry")
	}

	// Clean up internals.
	s.pingTimer.Stop()

	for _, envelope := range envelopes {
		var payload []byte
		var err error
		switch s.format {
		case SessionFormatEVR:
			if s.logger.Core().Enabled(zap.DebugLevel) {
				s.logger.Warn("Blocked attempt to send protobuf message to EVR client.", zap.Any("envelope", envelope))
			}
			continue
		case SessionFormatProtobuf:
			payload, err = proto.Marshal(envelope)
		case SessionFormatJson:
			fallthrough
		default:
			if buf, err := s.protojsonMarshaler.Marshal(envelope); err == nil {
				payload = buf
			}
		}
		if err != nil {
			s.logger.Warn("Could not marshal envelope", zap.Error(err))
			continue
		}

		if isDebug {
			switch envelope.Message.(type) {
			case *rtapi.Envelope_Error:
				s.logger.Debug("Sending error message", zap.Binary("payload", payload))
			default:
				s.logger.Debug(fmt.Sprintf("Sending %T message", envelope.Message), zap.Any("envelope", envelope))
			}
		}

		s.Lock()
		if err := s.conn.SetWriteDeadline(time.Now().Add(s.writeWaitDuration)); err != nil {
			s.Unlock()
			s.logger.Warn("Failed to set write deadline", zap.Error(err))
			continue
		}
		if err := s.conn.WriteMessage(s.wsMessageType, payload); err != nil {
			s.Unlock()
			s.logger.Warn("Could not write message", zap.Error(err))
			continue
		}
		s.Unlock()
	}

	// Send close message.
	if err := s.conn.WriteControl(websocket.CloseMessage, []byte{}, time.Now().Add(s.writeWaitDuration)); err != nil {
		// This may not be possible if the socket was already fully closed by an error.
		s.logger.Debug("Could not send close message", zap.Error(err))
	}
	// Close WebSocket.
	if err := s.conn.Close(); err != nil {
		s.logger.Debug("Could not close", zap.Error(err))
	}

	logSessionClosed(s.logger, msg, reason)

	// Fire an event for session end.
	if fn := s.runtime.EventSessionEnd(); fn != nil {
		fn(s.userID.String(), s.username.Load(), s.vars, s.expiry, s.id.String(), s.clientIP, s.clientPort, s.lang, time.Now().UTC().Unix(), msg)
	}
}

// inboundRateLimiter is a per-session token-bucket limiter for inbound EVR
// messages. It gates message dispatch in the IncomingLoop above (SEC-2):
// without it a single established WebSocket can submit messages as fast as the
// TCP window allows, turning any cheap-request/expensive-handler pair — e.g.
// SEC-1's ConfigRequest -> storage read — into a sustained database-exhaustion
// DoS. Connection-level rate limits do not throttle messages within an already-
// established socket, so the per-session cap lives here alongside the loop that
// enforces it.
//
// A nil *inboundRateLimiter allows everything (limiter disabled via config).
type inboundRateLimiter struct {
	limiter *rate.Limiter
	dropped atomic.Int64 // total messages dropped, for the audit counter
	lastLog atomic.Int64 // unix-nano of the last emitted drop warn log
}

// newInboundRateLimiter builds a limiter allowing perSec messages/second with
// the given burst. If perSec <= 0 the limiter is disabled and nil is returned
// (a nil limiter allows all messages). A non-positive burst defaults to perSec.
func newInboundRateLimiter(perSec, burst int) *inboundRateLimiter {
	if perSec <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = perSec
	}
	return &inboundRateLimiter{
		limiter: rate.NewLimiter(rate.Limit(perSec), burst),
	}
}

// allow reports whether one inbound message may be dispatched now. On denial it
// records the drop for the audit counter. A nil limiter always allows.
func (l *inboundRateLimiter) allow() bool {
	if l == nil {
		return true
	}
	if l.limiter.Allow() {
		return true
	}
	l.dropped.Inc()
	return false
}

// droppedTotal returns the total number of messages this limiter has dropped.
// A nil limiter has dropped nothing.
func (l *inboundRateLimiter) droppedTotal() int64 {
	if l == nil {
		return 0
	}
	return l.dropped.Load()
}

// logDue reports whether a drop warning should be emitted now, rate-limited to
// at most once per minIntervalNano, so the warn log cannot itself be turned
// into a flood. A nil limiter never logs.
func (l *inboundRateLimiter) logDue(nowNano, minIntervalNano int64) bool {
	if l == nil {
		return false
	}
	last := l.lastLog.Load()
	if nowNano-last < minIntervalNano {
		return false
	}
	return l.lastLog.CompareAndSwap(last, nowNano)
}
