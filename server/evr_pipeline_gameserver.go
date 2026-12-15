package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fmt"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"
)

const MINIMUM_NATIVE_SERVER_VERSION = "2.0.0"
const NoValidationTag = "novalidation"
const RegionDefault = "default"
const RegionCodesMaxCount = 10
const RegionCodeMaxLength = 32

var (
	ErrGameServerPresenceNotFound = errors.New("game server presence not found")
)

// cgnatRange is the RFC 6598 shared address space (Carrier-Grade NAT). net.IP's
// IsPrivate does NOT classify it as private, so it is checked explicitly.
var cgnatRange = net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// isInternalIP reports whether ip is a genuine private/internal address that a
// remote client on the public internet cannot reach: RFC1918 (10/8, 172.16/12,
// 192.168/16), RFC6598 CGNAT (100.64/10), loopback (127/8, ::1), and link-local
// (169.254/16, fe80::/10). A nil IP is not internal (callers treat nil as the
// already-empty slot). Anything that is not internal is a routable public
// address, which is forbidden in the endpoint's internal slot (issue #465).
func isInternalIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsPrivate() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil && cgnatRange.Contains(ip4) {
		return true
	}
	return false
}

// normalizeInternalIP enforces the issue #465 invariant that the endpoint's
// internal slot holds a genuine private/internal address or nothing. A
// private/internal address is returned unchanged; a routable public address is
// normalized to nil (dropped) so the server still registers and serves via its
// external IP. The second return reports whether a public address was dropped,
// so the caller can warn the operator that their internal_ip is misconfigured.
// A nil input returns nil with dropped=false (the slot was already empty).
func normalizeInternalIP(ip net.IP) (normalized net.IP, dropped bool) {
	if ip == nil || isInternalIP(ip) {
		return ip, false
	}
	return nil, true
}

// serverProbeTarget returns the address nakama probes when a game server
// connects and while it is monitored. Per ADR 0002 req 1, nakama pings ONLY the
// external IP: the internal IP is a LAN address that nakama itself may not be
// able to reach, so it is never a probe target. Routing every health check
// through this helper keeps the invariant in one place.
func serverProbeTarget(ep evr.Endpoint) net.IP {
	return ep.ExternalIP
}

// sendDiscordServerError sends a formatted error message about a specific game server to the user on discord
func sendDiscordServerError(internalIP net.IP, externalIP net.IP, port uint16, serverID uint64, errMsg string, discordId string, logger *zap.Logger, bot *discordgo.Session) {
	if bot != nil && discordId != "" {
		channel, err := bot.UserChannelCreate(discordId)
		if err != nil {
			logger.Warn("Failed to create user channel", zap.Error(err))
			return
		}

		embed := &discordgo.MessageEmbed{
			Title:       "❌ Game Server Registration Failed",
			Description: "The broadcaster could not be reached during validation.",
			Color:       0xFF0000, // Red color
			Fields: []*discordgo.MessageEmbedField{
				{
					Name:   "Internal IP",
					Value:  fmt.Sprintf("`%s:%d`", internalIP.String(), port),
					Inline: true,
				},
				{
					Name:   "External IP",
					Value:  fmt.Sprintf("`%s:%d`", externalIP.String(), port),
					Inline: true,
				},
				{
					Name:   "Server ID",
					Value:  fmt.Sprintf("`%d`", serverID),
					Inline: false,
				},
				{
					Name:   "Error Details",
					Value:  fmt.Sprintf("```\n%s\n```", errMsg),
					Inline: false,
				},
			},
			Timestamp: time.Now().Format(time.RFC3339),
			Footer: &discordgo.MessageEmbedFooter{
				Text: "Ensure your server is reachable and ports are forwarded correctly",
			},
		}

		_, err = bot.ChannelMessageSendEmbed(channel.ID, embed)
		if err != nil {
			logger.Warn("Failed to send message to user", zap.Error(err))
			return
		}
	}
}

// errFailedRegistration sends a failure message to the broadcaster and closes the session
func errFailedRegistration(session *sessionWS, logger *zap.Logger, err error, code evr.BroadcasterRegistrationFailureCode) error {
	// Skip this step in the stack of the logger
	logger = logger.WithOptions(zap.AddCallerSkip(1))
	logger.Warn("Failed to register game server", zap.Error(err))
	envelope := &rtapi.Envelope{
		Message: &rtapi.Envelope_Error{
			Error: &rtapi.Error{
				Code:    int32(rtapi.Error_CODE_REGISTRATION_FAILED),
				Message: err.Error(),
			},
		},
	}
	msg, msgErr := evr.NewNEVRProtobufMessageV1(envelope)
	if msgErr != nil {
		if sendErr := session.SendEvrUnrequire(evr.NewBroadcasterRegistrationFailure(code)); sendErr != nil {
			logger.Warn("Failed to send legacy registration failure message", zap.Error(sendErr))
		}
	} else {
		if sendErr := session.SendEvrUnrequire(msg, evr.NewBroadcasterRegistrationFailure(code)); sendErr != nil {
			logger.Warn("Failed to send registration failure message", zap.Error(sendErr))
		}
	}
	// Closing now would cancel the session's outgoing loop and drop the frame queued
	// above, so the server would see only a bare close (1005) and never the failure
	// code. Wait up to one write wait for it to flush, then close. This also holds
	// the read loop, which runs this handler and would otherwise close the session
	// itself the moment an error is returned. If the session closes on its own
	// first, stop waiting: Close is idempotent, so nothing is closed twice and no
	// goroutine is left behind.
	select {
	case <-time.After(session.writeWaitDuration):
	case <-session.Context().Done():
	}
	session.Close(err.Error(), runtime.PresenceReasonDisconnect)
	return fmt.Errorf("failed to register game server: %w", err)
}

// gameserverRegistrationRequest handles the game server registration request from the game server.
//
// This function utilizes various URL parameters that are parsed during WebSocket session initialization.
// For comprehensive documentation of all URL parameters, see: docs/game-server-url-parameters.md
//
// Key URL parameters used in this function:
//   - discordid/discord_id: Discord user ID for authentication
//   - password: Authentication password
//   - serveraddr: External server address (IP:port format)
//   - tags: Comma-delimited server tags
//   - guilds: Comma-delimited Discord guild IDs
//   - regions: Comma-delimited geographic regions
//   - features: Comma-delimited supported features
//   - geo_precision: Geohash precision (0-12)
//   - debug: Enable debug mode
//   - verbose: Enable verbose logging
func (p *EvrPipeline) gameserverRegistrationRequest(logger *zap.Logger, session *sessionWS, in *rtapi.Envelope) error {
	request := in.GetGameServerRegistration()
	if request == nil {
		return fmt.Errorf("envelope missing GameServerRegistration payload")
	}
	var (
		loginSessionID = uuid.FromStringOrNil(request.LoginSessionId)
		serverID       = request.ServerId
		regionHash     = evr.Symbol(request.Region)
		internalIP     = net.ParseIP(request.InternalIpAddress)
		externalIP     = net.ParseIP(session.ClientIP())
		externalPort   = uint16(request.Port)
		versionLock    = evr.Symbol(request.VersionLock)
	)

	// Validate the internal IP is actually parseable (reject garbage input)
	if request.InternalIpAddress != "" && internalIP == nil {
		return errFailedRegistration(session, logger, fmt.Errorf("invalid internal IP address: %s", request.InternalIpAddress), evr.BroadcasterRegistration_Unknown)
	}

	// Enforce the single-external-IP topology (issue #465 / ADR 0001): the
	// internal endpoint slot must be a genuine private/internal address or
	// empty. A routable public address here is publicly reachable, so the EVR
	// client tries it and stalls when it ICMP-rejects or times out. Normalize a
	// public internal IP to empty so the server still registers and serves via
	// its external IP; the registration is not rejected.
	if normalized, dropped := normalizeInternalIP(internalIP); dropped {
		logger.Warn("Game server internal_ip is a public address; normalizing to empty (server will serve via external IP). Configure a private/internal address (RFC1918, CGNAT 100.64/10, loopback, or link-local) or leave it empty.",
			zap.String("internal_ip", internalIP.String()),
			zap.Uint64("server_id", serverID))
		internalIP = normalized
	}

	// Null out the internal IP when it duplicates the external IP. The internal
	// slot is only useful when Nakama and the game server share a LAN; when both
	// addresses are the same the field adds no information and the ping retry
	// would just repeat the same probe.
	if internalIP != nil && internalIP.Equal(externalIP) {
		logger.Debug("Game server internal_ip equals external_ip; clearing internal_ip",
			zap.String("ip", internalIP.String()),
			zap.Uint64("server_id", serverID))
		internalIP = nil
	}

	isNative := false
	if uuid.FromStringOrNil(request.LoginSessionId) != uuid.Nil {
		isNative = true
		logger.Info("Game server registration request", zap.String("login_session_id", loginSessionID.String()), zap.Uint64("server_id", serverID), zap.String("internal_ip", internalIP.String()), zap.Uint16("port", externalPort), zap.String("region", regionHash.String()), zap.String("version_lock", versionLock.String()), zap.Uint32("time_step_usecs", request.TimeStepUsecs), zap.String("version", request.Version))
		if err := checkNativeServerVersion(request.Version); err != nil {
			logger.Warn("Game server version refused", zap.String("version", request.Version), zap.String("minimum_version", MINIMUM_NATIVE_SERVER_VERSION), zap.Error(err))
			return errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Unknown)
		}

		// Get the login session ID
		loginSession := p.nk.sessionRegistry.Get(loginSessionID)
		if loginSession == nil {
			return errFailedRegistration(session, logger, errors.New("failed to get login session"), evr.BroadcasterRegistration_Unknown)
		}

		loginSessionWS, ok := loginSession.(*sessionWS)
		if !ok {
			return errFailedRegistration(session, logger, errors.New("login session is not a WebSocket session"), evr.BroadcasterRegistration_Unknown)
		}
		if err := Secondary(session, loginSessionWS, true, false); err != nil {
			return errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Unknown)
		}
	}

	if session.userID.IsNil() {
		return errFailedRegistration(session, logger, errors.New("game server is not authenticated"), evr.BroadcasterRegistration_Unknown)
	}

	ctx := session.Context()
	params, ok := LoadParams(ctx)
	if !ok {
		return fmt.Errorf("session parameters not provided")
	}
	applyRegistrationMessage(params, request)

	userIDStr := session.userID.String()

	if err := BroadcasterSession(session, session.userID, "broadcaster:"+session.Username(), serverID); err != nil {
		return fmt.Errorf("failed to create broadcaster session: %w", err)
	}

	logger = logger.With(zap.String("uid", userIDStr), zap.String("discord_id", params.DiscordID()))

	// Get a list of the user's guild memberships and set to the largest one
	guildGroups, err := GuildUserGroupsList(ctx, p.nk, p.guildGroupRegistry, userIDStr)
	if err != nil {
		return fmt.Errorf("failed to get guild groups: %w", err)
	}
	if len(guildGroups) == 0 {
		return fmt.Errorf("user is not in any guild groups")
	}

	params.guildGroups = guildGroups
	StoreParams(ctx, params)

	// By default, use the client's IP address as the external IP address

	// If the external IP address is specified in the config.json, use it instead of the system's external IP
	if params.externalServerAddr != "" {
		parts := strings.Split(params.externalServerAddr, ":")
		if len(parts) != 2 {
			return errFailedRegistration(session, logger, fmt.Errorf("invalid external IP address: %s. it must be `ip:port`", params.externalServerAddr), evr.BroadcasterRegistration_Unknown)
		}

		// If the external IP address is not a valid IP address, look it up as a hostname
		if externalIP = net.ParseIP(parts[0]); externalIP == nil {
			if ips, err := net.LookupIP(parts[0]); err != nil {
				return errFailedRegistration(session, logger, fmt.Errorf("invalid address `%s`: %w", parts[0], err), evr.BroadcasterRegistration_Unknown)
			} else {
				externalIP = ips[0]
			}
		}

		// Parse the external port
		if p, err := strconv.ParseUint(parts[1], 10, 16); err != nil {
			return errFailedRegistration(session, logger, fmt.Errorf("invalid external port: %s", parts[1]), evr.BroadcasterRegistration_Unknown)
		} else {
			externalPort = uint16(p)
		}
	}

	// Include all guilds by default, or if "any" is in the list
	includeAll := false
	if len(params.serverGuilds) == 0 || slices.Contains(params.serverGuilds, "any") {
		includeAll = true
	}

	// Filter the guild groups to host for
	hostingGroupIDs := make([]uuid.UUID, 0)
	for _, gg := range guildGroups {

		// Must be a server host and not suspended
		if !gg.IsServerHost(userIDStr) || gg.IsSuspended(userIDStr, nil) {
			continue
		}

		// Include the group if it is in the list of server guilds, includes "any" or is empty
		if includeAll || slices.Contains(params.serverGuilds, gg.GuildID) {
			hostingGroupIDs = append(hostingGroupIDs, gg.ID())
		}
	}

	// Warn the user that using regionHash is deprecated.
	// Allow unspecified or default region in the -serverregion argument
	allowedRegions := []evr.Symbol{0, evr.UnspecifiedRegion, evr.DefaultRegion}

	if !slices.Contains(allowedRegions, regionHash) {
		// Send the message to the user that the serverregion command line argument is deprecated
		warning := "The 'serverregion' command line argument is deprecated. Please use the 'regions' URL parameter instead. Include 'default' to be in the public matchmaking pool."
		go SendUserMessage(ctx, p.discordCache.dg, params.DiscordID(), warning)
		logger.Debug(warning, zap.String("region_hash", regionHash.String()))
		params.serverRegions = append(params.serverRegions, "default")
	}

	// Build region codes and default region using a helper
	regionCodes, defaultRegion, ipInfo := p.buildRegionCodes(ctx, logger, params.serverRegions, params.defaultRegion, externalIP, serverID)

	logger = logger.With(zap.Any("group_ids", hostingGroupIDs), zap.Strings("tags", params.serverTags), zap.Strings("regions", regionCodes))

	// Create the broadcaster config
	config := NewGameServerPresence(session.UserID(), session.id, serverID, internalIP, externalIP, externalPort, hostingGroupIDs, defaultRegion, regionCodes, versionLock, params.serverTags, params.supportedFeatures, request.TimeStepUsecs, ipInfo, params.geoHashPrecision, isNative, request.Version)
	config.InstalledLevels = installedLevelsFromRegistration(request.InstalledLevels)

	logger = logger.With(zap.String("internal_ip", internalIP.String()), zap.String("external_ip", externalIP.String()), zap.Uint16("port", externalPort))

	// Check if "novalidation" tag is present
	hasNoValidation := slices.Contains(params.serverTags, NoValidationTag)

	// Give the server some time to start up
	time.Sleep(2 * time.Second)

	// Validate connectivity to the game server.
	isAlive := false
	var (
		pingRTT      time.Duration
		pingAttempts int
	)

	if !hasNoValidation {
		// Check if the broadcaster is available
		retries := 3
		var rtt time.Duration
		for range retries {
			pingAttempts++
			rtt, err = BroadcasterHealthcheck(p.internalIP, serverProbeTarget(config.Endpoint), int(config.Endpoint.Port), 500*time.Millisecond)
			if err != nil {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			if rtt >= 0 {
				isAlive = true
				pingRTT = rtt
				break
			}
		}
		if !isAlive {
			// If the broadcaster is not available, send an error message to the user on discord
			logger.Error("Broadcaster could not be reached", zap.Error(err))
			errorMessage := fmt.Sprintf("Broadcaster (internal: %s:%d, external: %s:%d, Server ID: %d) could not be reached: %v",
				config.Endpoint.InternalIP, config.Endpoint.Port, config.Endpoint.ExternalIP, config.Endpoint.Port, config.ServerID, err)
			errMsg := fmt.Sprintf("Could not reach server at internal %s:%d / external %s:%d: %v",
				config.Endpoint.InternalIP, config.Endpoint.Port, config.Endpoint.ExternalIP, config.Endpoint.Port, err)
			go sendDiscordServerError(config.Endpoint.InternalIP, config.Endpoint.ExternalIP, config.Endpoint.Port, config.ServerID, errMsg, params.DiscordID(), logger, p.discordCache.dg)
			return errFailedRegistration(session, logger, errors.New(errorMessage), evr.BroadcasterRegistration_Failure)
		}
	} else {
		// Server has "novalidation" tag - send audit message and DM
		logger.Warn("Game server registered with 'novalidation' tag", zap.Strings("tags", params.serverTags))

		// Send audit message to all guilds this server is hosting for
		auditMessage := fmt.Sprintf("Game server registered with 'novalidation' tag by <@%s> (Server ID: %d, internal: %s:%d, external: %s:%d)",
			params.DiscordID(), config.ServerID, config.Endpoint.InternalIP, config.Endpoint.Port, config.Endpoint.ExternalIP, config.Endpoint.Port)
		for _, gg := range guildGroups {
			go func(guildGroup *GuildGroup) {
				if _, err := AuditLogSendGuild(p.discordCache.dg, guildGroup, auditMessage); err != nil {
					logger.Warn("Failed to send audit message", zap.Error(err), zap.String("guild_id", guildGroup.GuildID))
				}
			}(gg)
		}

		// Send DM to the user
		dmMessage := fmt.Sprintf("⚠️ Your game server (Server ID: %d, internal: %s:%d, external: %s:%d) has been registered with 'novalidation' tag. This is for testing purposes only. The server will not be validated for connectivity.",
			config.ServerID, config.Endpoint.InternalIP, config.Endpoint.Port, config.Endpoint.ExternalIP, config.Endpoint.Port)
		if _, err := SendUserMessage(ctx, p.discordCache.dg, params.DiscordID(), dmMessage); err != nil {
			logger.Warn("Failed to send DM to user", zap.Error(err))
		}
	}

	status := config.GetStatus()

	// Join the monitoring stream
	if err := p.nk.StreamUserUpdate(StreamModeGameServer, session.ID().String(), "", "", config.GetUserId(), config.GetSessionId(), false, false, status); err != nil {
		logger.Warn("Failed to update game server stream", zap.Error(err))
		return errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Failure)
	}

	// Join the game server to the game server pool streams
	for _, gID := range config.GroupIDs {
		if err := p.nk.StreamUserUpdate(StreamModeGameServer, gID.String(), "", "", config.GetUserId(), config.GetSessionId(), false, false, status); err != nil {
			logger.Warn("Failed to update game server stream", zap.Error(err))
			return errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Failure)
		}
	}

	// If this server is hosting for any guild with EnableGlobalPingForServers enabled, include it in the global ping pool.
	for _, gg := range guildGroups {
		if gg.EnableGlobalPingForServers {
			if err := p.nk.StreamUserUpdate(StreamModeGameServer, uuid.Nil.String(), "", "", config.GetUserId(), config.GetSessionId(), false, false, status); err != nil {
				logger.Warn("Failed to update game server stream", zap.Error(err))
				return errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Failure)
			}
			break
		}
	}

	// Monitor the game server and create new parking matches as needed.
	go func() {
		// Create the initial parking match for the game server.
		if _, err = newGameServerParkingMatch(NewRuntimeGoLogger(logger), p.nk, config); err != nil {
			errFailedRegistration(session, logger, err, evr.BroadcasterRegistration_Failure)
			session.Close("Game server match lookup error", runtime.PresenceReasonDisconnect)
			return
		}
		// Start monitoring the game server presence.
		for {
			select {
			case <-session.Context().Done():
				logger.Info("Game server session closed, stopping monitoring")
				return
			case <-time.After(5 * time.Second):
				// Check if the game server is still alive
				rtts, err := BroadcasterRTTcheck(p.internalIP, serverProbeTarget(config.Endpoint), int(config.Endpoint.Port), 5, 500*time.Millisecond)
				if err != nil || len(rtts) == 0 {
					logger.Warn("Game server is not responding", zap.Error(err), zap.String("endpoint", config.Endpoint.String()))
					// Send the discord error
					errDetail := "no response"
					if err != nil {
						errDetail = err.Error()
					}
					errMsg := fmt.Sprintf("Server not responding at internal %s:%d / external %s:%d: %s",
						config.Endpoint.InternalIP, config.Endpoint.Port, config.Endpoint.ExternalIP, config.Endpoint.Port, errDetail)
					go sendDiscordServerError(config.Endpoint.InternalIP, config.Endpoint.ExternalIP, config.Endpoint.Port, config.ServerID, errMsg, params.DiscordID(), logger, p.discordCache.dg)
				}
			}
			// If the game server is alive, check if it is still in a match
			if matchID, _, err := GameServerBySessionID(p.nk, session.ID()); err != nil {
				if errors.Is(err, ErrGameServerPresenceNotFound) {
					logger.Debug("Game server presence not found")
					session.Close("Game server presence not found", runtime.PresenceReasonDisconnect)
					return
				}
			} else {
				// Check if the match is still active
				if match, err := p.nk.MatchGet(session.Context(), matchID.String()); err != nil {
					// Close the session if the match lookup failed
					logger.Warn("Game server match lookup error.", zap.Error(err), zap.String("match_id", matchID.String()), zap.String("session_id", session.ID().String()))
					session.Close("Game server match lookup error", runtime.PresenceReasonDisconnect)
				} else if match == nil {
					logger.Debug("Game server match not found, creating a new parking match")
					// Create a new parking match
					if _, err = newGameServerParkingMatch(NewRuntimeGoLogger(logger), p.nk, config); err != nil {
						session.Close("Game server match lookup error", runtime.PresenceReasonDisconnect)
						return
					}
				} else {
					// If the match is still active, continue monitoring
					continue
				}
			}
		}
	}()

	if ServiceSettings().EnableContinuousGameserverHealthCheck {
		go HealthCheckStart(ctx, logger, p.nk, session, p.internalIP, serverProbeTarget(config.Endpoint), int(config.Endpoint.Port), 500*time.Millisecond)
	}

	// Build protobuf registration success message
	envelope := &rtapi.Envelope{
		Message: &rtapi.Envelope_GameServerRegistrationSuccess{
			GameServerRegistrationSuccess: &rtapi.GameServerRegistrationSuccessMessage{
				ServerId:          config.ServerID,
				ExternalIpAddress: config.Endpoint.ExternalIP.String(),
			},
		},
	}

	protobufMsg, err := evr.NewNEVRProtobufMessageV1(envelope)
	if err != nil {
		logger.Warn("Failed to create protobuf registration success message", zap.Error(err))
		// Fall back to legacy only
		if err := session.SendEvrUnrequire(evr.NewBroadcasterRegistrationSuccess(config.ServerID, config.Endpoint.ExternalIP)); err != nil {
			return err
		}
		logGameServerRegistered(logger, config, pingRTT, pingAttempts, hasNoValidation)
		return nil
	}

	if err := session.SendEvrUnrequire(protobufMsg, evr.NewBroadcasterRegistrationSuccess(config.ServerID, config.Endpoint.ExternalIP)); err != nil {
		return err
	}
	logGameServerRegistered(logger, config, pingRTT, pingAttempts, hasNoValidation)
	return nil
}

// applyRegistrationMessage overlays the registration message onto the session
// parameters parsed from the server's WebSocket URL. A value set in the message
// wins. An unset (zero) value leaves the URL parameter standing, so a server that
// does not send fields 10-19 keeps its URL configuration. Proto3 scalars cannot
// tell zero from unset, so debug, verbose and geo_precision can be turned on or
// set from the message but not forced off or to zero over a URL value.
// Message values go through the same patterns and length caps as the URL values.
func applyRegistrationMessage(params *SessionParameters, msg *rtapi.GameServerRegistrationMessage) {
	if regions := sanitizeList(msg.Regions, 32, regionPattern); len(regions) > 0 {
		params.serverRegions = regions
	}
	if guilds := sanitizeList(msg.Guilds, 32, guildPattern); len(guilds) > 0 {
		params.serverGuilds = guilds
	}
	if tags := sanitizeList(msg.Tags, 32, tagsPattern); len(tags) > 0 {
		params.serverTags = tags
	}
	if features := sanitizeList(msg.Features, 32, featurePattern); len(features) > 0 {
		params.supportedFeatures = features
	}
	if requires := sanitizeList(msg.Requires, 32, featurePattern); len(requires) > 0 {
		params.requiredFeatures = requires
	}
	// A required feature is also a supported one (see session_ws.go), whichever source it came from.
	for _, f := range params.requiredFeatures {
		if !slices.Contains(params.supportedFeatures, f) {
			params.supportedFeatures = append(params.supportedFeatures, f)
		}
	}
	slices.Sort(params.supportedFeatures)

	if v := sanitizeQueryValue(msg.DefaultRegion, 32, regionPattern); v != "" {
		params.defaultRegion = v
	}
	if msg.GeoPrecision != 0 {
		params.geoHashPrecision = min(max(int(msg.GeoPrecision), 0), 12)
	}
	if v := sanitizeQueryValue(msg.ServerAddress, 64, nil); v != "" {
		params.externalServerAddr = v
	}
	if msg.Debug {
		params.enableAllRemoteLogs = true
	}
	if msg.Verbose {
		params.relayOutgoing = true
	}
}

// installedLevelsFromRegistration converts the CSymbol64 level hashes from the registration message.
func installedLevelsFromRegistration(levels []uint64) []evr.Symbol {
	if len(levels) == 0 {
		return nil
	}
	out := make([]evr.Symbol, 0, len(levels))
	for _, l := range levels {
		out = append(out, evr.Symbol(l))
	}
	return out
}

// buildRegionCodes constructs the region codes list and determines the default region.
// It respects URL-provided regions, preserves "default" if present, adds command-line region
// hash, prioritizes IP-derived regions when available, and enforces limits/truncation.
func (p *EvrPipeline) buildRegionCodes(ctx context.Context, logger *zap.Logger, serverRegions []string, generatedRegion string, externalIP net.IP, serverID uint64) ([]string, string, IPInfo) {
	// Start with URL params regions
	regionCodes := make([]string, 0, len(serverRegions))

	if len(serverRegions) == 0 {
		regionCodes = append(regionCodes, RegionDefault)
	} else {
		// Append the user provided regions first
		regionCodes = append(regionCodes, serverRegions...)
	}

	// Limit early to RegionCodesMaxCount to keep processing light
	if len(regionCodes) > RegionCodesMaxCount {
		regionCodes = regionCodes[:RegionCodesMaxCount]
	}

	// Truncate to RegionCodeMaxLength characters
	for i, r := range regionCodes {
		if len(r) > RegionCodeMaxLength {
			regionCodes[i] = r[:RegionCodeMaxLength]
		}
	}

	// Append server ID marker (as used by client UI)
	regionCodes = append(regionCodes, fmt.Sprintf("0x%x", serverID))

	// Pull IP intelligence and prioritize IPQS-derived regions
	var ipInfo IPInfo
	if info, err := p.ipInfoCache.Get(ctx, externalIP.String()); err != nil {
		logger.Warn("Failed to get IPQS data", zap.Error(err))
	} else if info != nil {
		ipInfo = info
		ipqsRegion := LocationToRegionCode(info.CountryCode(), info.Region(), info.City())
		ipqsRegionShort := LocationToRegionCode(info.CountryCode(), info.Region(), "")
		ipqsCountry := LocationToRegionCode(info.CountryCode(), "", "")

		// Set default region from IPQS if not already set
		if generatedRegion == "" {
			generatedRegion = ipqsRegionShort
		}

		regionCodes = append(regionCodes, ipqsRegion, ipqsRegionShort, ipqsCountry)
	}

	// Normalize defaultRegion
	generatedRegion = strings.ToLower(strings.ReplaceAll(generatedRegion, " ", ""))

	// Validate and normalize all region codes
	for _, r := range serverRegions {
		validated := strings.ToLower(strings.ReplaceAll(r, " ", "-"))
		if validated != "" {
			regionCodes = append(regionCodes, validated)
		}
	}
	slices.Sort(regionCodes)

	// remove duplicates while preserving order and prioritize generatedRegion if it exists in the list
	for i := 1; i < len(regionCodes); i++ {
		if c := regionCodes[i]; c == regionCodes[i-1] || c == "" {
			regionCodes = append(regionCodes[:i], regionCodes[i+1:]...)
			i--
		}
	}

	if !slices.Contains(regionCodes, generatedRegion) {
		regionCodes = append(regionCodes, generatedRegion)
	} else {
		// Move generatedRegion to the beginning to prioritize it
		for i, r := range regionCodes {
			if r == generatedRegion {
				copy(regionCodes[1:i+1], regionCodes[0:i])
				regionCodes[0] = generatedRegion
				break
			}
		}
	}

	// Remove duplicates while preserving order
	seen := make(map[string]struct{})
	uniqueRegionCodes := make([]string, 0, len(regionCodes))
	for _, r := range regionCodes {
		if r == "" {
			continue
		}
		if _, exists := seen[r]; !exists {
			seen[r] = struct{}{}
			uniqueRegionCodes = append(uniqueRegionCodes, r)
		}
	}
	regionCodes = uniqueRegionCodes

	// If no regions were explicitly provided, always ensure "default" is present
	// so the server participates in the public matchmaking pool.
	if len(serverRegions) == 0 && !slices.Contains(regionCodes, RegionDefault) {
		regionCodes = append(regionCodes, RegionDefault)
	}

	return regionCodes, generatedRegion, ipInfo
}

func newGameServerParkingMatch(logger runtime.Logger, nk runtime.NakamaModule, p runtime.Presence) (*MatchID, error) {
	ctx := context.Background()
	params := map[string]any{
		"gameserver": p.GetStatus(),
	}
	// Create the match
	matchIDStr, err := nk.MatchCreate(ctx, EVRLobbySessionMatchModule, params)
	if err != nil {
		return nil, fmt.Errorf("failed to create parking match: %w", err)
	}
	// Update the game server stream with the match ID.
	if err := nk.StreamUserUpdate(StreamModeGameServer, p.GetSessionId(), "", StreamLabelMatchService, p.GetUserId(), p.GetSessionId(), false, false, matchIDStr); err != nil {
		return nil, fmt.Errorf("failed to update game server stream: %w", err)
	}
	matchID := MatchIDFromStringOrNil(matchIDStr)
	// Trigger the MatchJoin event if the match was created successfully.
	if _nk, ok := nk.(*RuntimeGoNakamaModule); ok {
		if session := _nk.sessionRegistry.Get(uuid.FromStringOrNil(p.GetSessionId())); session != nil {
			found, allowed, _, reason, _, _ := _nk.matchRegistry.JoinAttempt(session.Context(), matchID.UUID, matchID.Node, session.UserID(), session.ID(), session.Username(), session.Expiry(), session.Vars(), session.ClientIP(), session.ClientPort(), p.GetNodeId(), nil)
			if !found {
				return nil, fmt.Errorf("match not found: %s", matchID.String())
			}
			if !allowed {
				return nil, fmt.Errorf("join not allowed: %s", reason)
			}

			// Trigger the MatchJoin event.
			stream := PresenceStream{Mode: StreamModeMatchAuthoritative, Subject: matchID.UUID, Label: matchID.Node}
			m := PresenceMeta{
				Username: session.Username(),
				Format:   session.Format(),
			}
			if success, _ := _nk.tracker.Track(session.Context(), session.ID(), stream, session.UserID(), m); success {
				// Kick the user from any other matches they may be part of.
				// WARNING This cannot be used during transition. It will kick the player from their current match.
				//p.tracker.UntrackLocalByModes(session.ID(), matchStreamModes, stream)
			}
		}
	}
	logger.WithField("mid", matchIDStr).Info("New parking match")
	return &matchID, nil
}

func HealthCheckStart(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, session Session, localIP net.IP, remoteIP net.IP, port int, timeout time.Duration) {
	const (
		pingRequestSymbol               uint64 = 0x997279DE065A03B0
		RawPingAcknowledgeMessageSymbol uint64 = 0x4F7AE556E0B77891
	)

	var (
		sessionID  = session.ID()
		localAddr  = &net.UDPAddr{IP: net.ParseIP("0.0.0.0"), Port: 0}
		remoteAddr = &net.UDPAddr{IP: remoteIP, Port: int(port)}

		baseMetricsTags = map[string]string{
			"mode":              "unassigned",
			"operator_id":       session.UserID().String(),
			"operator_username": strings.TrimPrefix("broadcaster:", session.Username()),
			"external_ip":       remoteAddr.String(),
		}
	)

	logger = logger.With(zap.String("external_ip", remoteAddr.String()))

	// Establish a UDP connection to the specified address
	conn, err := net.DialUDP("udp", localAddr, remoteAddr)
	if err != nil {
		logger.Error("could not establish connection", zap.Error(err))
		return
	}
	defer conn.Close() // Ensure the connection is closed when the function ends

	var (

		// Construct the raw ping request message
		request       = make([]byte, 16)
		response      = make([]byte, 16)
		pingAckPrefix = make([]byte, 8)
	)
	binary.LittleEndian.PutUint64(request[:8], pingRequestSymbol) // Add the ping request symbol
	binary.LittleEndian.PutUint64(pingAckPrefix, RawPingAcknowledgeMessageSymbol)

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		// Generate a random 8-byte number for the ping request
		if _, err := rand.Read(request[8:]); err != nil {
			logger.Error("could not generate random number for ping request", zap.Error(err))
			return
		}

		// Clone the metrics tags
		tags := maps.Clone(baseMetricsTags)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Get the current match ID
			matchID, _, err := GameServerBySessionID(nk, sessionID)
			if err != nil {
				logger.Warn("Failed to get game server presence by session ID", zap.Error(err))
				continue
			} else if matchID.IsNil() || errors.Is(err, ErrGameServerPresenceNotFound) {
				continue
			}

			// Get the match label
			if l, err := MatchLabelByID(ctx, nk, matchID); err != nil {
				logger.Warn("Failed to get match label by ID", zap.Error(err))
			} else if l != nil {
				if l.LobbyType != UnassignedLobby {
					// match is active. add metadata.
					maps.Copy(tags, map[string]string{
						"mode":     l.Mode.String(),
						"level":    l.Level.String(),
						"type":     l.LobbyType.String(),
						"group_id": l.GetGroupID().String(),
					})
					ticker.Reset(500 * time.Millisecond)
				} else {
					ticker.Reset(2 * time.Second)
				}
			}
		}
		// Start the timer
		start := time.Now()

		// Set a deadline for the connection to prevent hanging indefinitely
		if err := conn.SetDeadline(start.Add(timeout)); err != nil {
			logger.Error("could not set deadline for connection to %v", zap.Error(err))
			return
		}

		// Send the ping request to the broadcaster
		if _, err := conn.Write(request); err != nil {
			logger.Error("could not send ping request to %v", zap.Error(err))
			return
		}

		// Read the response from the broadcaster
		if _, err := conn.Read(response); err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				logger.Warn("ping request timed out", zap.String("remote_addr", remoteAddr.String()), zap.Int("timeout_ms", int(timeout.Milliseconds())))
			}
			logger.Error("could not read ping response from %v", zap.Error(err))
			return
		}

		// Calculate the round trip time
		rtt := time.Since(start)

		// Check if the response's number matches the sent number, indicating a successful ping
		if ok := bytes.Equal(response, append(pingAckPrefix, request[8:]...)); !ok {
			logger.Error("received unexpected response.",
				zap.String("remote_addr", remoteAddr.String()),
				zap.String("request", fmt.Sprintf("%x", request)),
				zap.String("response", fmt.Sprintf("%x", response)))
			return
		}

		nk.MetricsTimerRecord("gameserver_rtt_duration", tags, rtt)
	}
}

func BroadcasterHealthcheck(localIP net.IP, remoteIP net.IP, port int, timeout time.Duration) (rtt time.Duration, err error) {
	const (
		pingRequestSymbol               uint64 = 0x997279DE065A03B0
		RawPingAcknowledgeMessageSymbol uint64 = 0x4F7AE556E0B77891
	)

	laddr := &net.UDPAddr{
		IP:   localIP,
		Port: 0,
	}

	raddr := &net.UDPAddr{
		IP:   remoteIP,
		Port: int(port),
	}
	// Establish a UDP connection to the specified address
	conn, err := net.DialUDP("udp", laddr, raddr)
	if err != nil {
		return 0, fmt.Errorf("could not establish connection to %v: %w", raddr, err)
	}
	defer conn.Close() // Ensure the connection is closed when the function ends

	// Set a deadline for the connection to prevent hanging indefinitely
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return 0, fmt.Errorf("could not set deadline for connection to %v: %w", raddr, err)
	}

	// Generate a random 8-byte number for the ping request
	token := make([]byte, 8)
	if _, err := rand.Read(token); err != nil {
		return 0, fmt.Errorf("could not generate random number for ping request: %w", err)
	}

	// Construct the raw ping request message
	request := make([]byte, 16)
	response := make([]byte, 16)
	binary.LittleEndian.PutUint64(request[:8], pingRequestSymbol) // Add the ping request symbol
	copy(request[8:], token)                                      // Add the random number

	// Start the timer
	start := time.Now()

	// Send the ping request to the broadcaster
	if _, err := conn.Write(request); err != nil {
		return 0, fmt.Errorf("could not send ping request to %v: %w", raddr, err)
	}

	// Read the response from the broadcaster
	if _, err := conn.Read(response); err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			return -1, fmt.Errorf("ping request to %v timed out (>%dms)", raddr, timeout.Milliseconds())
		}
		return 0, fmt.Errorf("could not read ping response from %v: %w", raddr, err)
	}
	// Calculate the round trip time
	rtt = time.Since(start)

	// Check if the response's symbol matches the expected acknowledge symbol
	if binary.LittleEndian.Uint64(response[:8]) != RawPingAcknowledgeMessageSymbol {
		return 0, fmt.Errorf("received unexpected response from %v: %v", raddr, response)
	}

	// Check if the response's number matches the sent number, indicating a successful ping
	if ok := binary.LittleEndian.Uint64(response[8:]) == binary.LittleEndian.Uint64(token); !ok {
		return 0, fmt.Errorf("received unexpected response from %v: %v", raddr, response)
	}

	return rtt, nil
}

func BroadcasterPortScan(lIP net.IP, rIP net.IP, startPort, endPort int, timeout time.Duration) (map[int]time.Duration, []error) {

	// Prepare slices to store results
	rtts := make(map[int]time.Duration, endPort-startPort+1)
	errs := make([]error, endPort-startPort+1)

	var wg sync.WaitGroup
	var mu sync.Mutex // Mutex to avoid race condition
	for port := startPort; port <= endPort; port++ {
		wg.Add(1)
		go func(port int) {
			defer wg.Done()

			rtt, err := BroadcasterHealthcheck(lIP, rIP, port, timeout)
			mu.Lock()
			if err != nil {
				errs[port-startPort] = err
			} else {
				rtts[port] = rtt
			}
			mu.Unlock()
		}(port)
	}
	wg.Wait()

	return rtts, errs
}

func BroadcasterRTTcheck(lIP net.IP, rIP net.IP, port, count int, timeout time.Duration) (rtts []time.Duration, err error) {
	// Guard against zero or negative count
	if count <= 0 {
		return []time.Duration{}, nil
	}

	// Create a slice to store round trip times (rtts)
	rtts = make([]time.Duration, count)
	// Set an overall timeout duration for the full check
	deadline := time.Now().Add(10 * time.Second)

	// Loop count times
	for i := range count {
		if time.Now().After(deadline) {
			// Timeout occurred, return an error
			return nil, fmt.Errorf("broadcaster RTT check timed out after %v", timeout)
		}
		// Perform a health check on the broadcaster
		rtt, err := BroadcasterHealthcheck(lIP, rIP, port, timeout)
		if err != nil {
			// If there's an error, set the rtt to -1
			rtts[i] = -1
			continue
		}
		// Record the rtt
		rtts[i] = rtt
		// Sleep for the duration of the latency before the next iteration (max 500ms)
		<-time.After(min(500*time.Millisecond, rtt))
	}
	return rtts, nil
}

func DetermineLocalIPAddress() (net.IP, error) {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return nil, err
	}
	return conn.LocalAddr().(*net.UDPAddr).IP, nil
}

func DetermineExternalIPAddress() (net.IP, error) {
	response, err := http.Get("https://api.ipify.org?format=text")
	if err != nil {
		return nil, err
	}

	defer response.Body.Close()

	data, _ := io.ReadAll(response.Body)
	addr := net.ParseIP(string(data))
	if addr == nil {
		return nil, errors.New("failed to parse IP address")
	}

	return addr, nil
}

func GameServerBySessionID(nk runtime.NakamaModule, sessionID uuid.UUID) (MatchID, runtime.Presence, error) {
	// Get the game server presence. The MatchID is stored in the status field of the presence.
	presences, err := nk.StreamUserList(StreamModeGameServer, sessionID.String(), "", StreamLabelMatchService, false, true)
	if err != nil {
		return MatchID{}, nil, err
	}

	if len(presences) == 0 {
		return MatchID{}, nil, ErrGameServerPresenceNotFound
	}

	presence := presences[0]

	matchID, err := MatchIDFromString(presence.GetStatus())
	if err != nil {
		return MatchID{}, nil, err
	}
	return matchID, presence, nil
}

// parseNevrVersion reads a nevr-runtime version as x/mod semver: "7.0.0", "v7.0.0-dev.3+abc", or the
// registration form "v7.0.0 (abc Release signed-release)", read up to the first space. It needs MAJOR.MINOR.PATCH:
// x/mod/semver also accepts the shorthands vMAJOR and vMAJOR.MINOR, and semver.org does not.
func parseNevrVersion(raw string) (string, bool) {
	v, _, _ := strings.Cut(raw, " ")
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	core := strings.TrimSuffix(strings.TrimSuffix(v, semver.Build(v)), semver.Prerelease(v))
	if !semver.IsValid(v) || strings.Count(core, ".") != 2 {
		return "", false
	}
	return v, true
}

// checkNativeServerVersion admits a game server whose version has semver precedence at or above
// MINIMUM_NATIVE_SERVER_VERSION (semver.org §9, §11: a pre-release sorts below its release).
func checkNativeServerVersion(version string) error {
	v, ok := parseNevrVersion(version)
	if !ok {
		return fmt.Errorf("game server version %q is not a valid semantic version", version)
	}
	if semver.Compare(v, "v"+MINIMUM_NATIVE_SERVER_VERSION) < 0 {
		return fmt.Errorf("game server version is below minimum required version: %s < %s", version, MINIMUM_NATIVE_SERVER_VERSION)
	}
	return nil
}

// logGameServerRegistered records one Info line for every successful game server
// registration, validated or not, once the success reply has been sent. Before it,
// a validated registration logged nothing at all, so "when did this server
// register, from where, and how long did the ping take" had no record.
// pingAttempts is how many healthchecks it took (0 when validation was skipped).
// The endpoints carry the port; the caller's logger already has a "port" field, so
// none is added here and the line never repeats a key. The initial parking match is
// created asynchronously and can still fail after this line.
func logGameServerRegistered(logger *zap.Logger, config *GameServerPresence, pingRTT time.Duration, pingAttempts int, validationSkipped bool) {
	logger.Info("Game server registered",
		zap.Uint64("server_id", config.ServerID),
		zap.String("operator_id", config.OperatorID.String()),
		zap.String("internal_endpoint", endpointString(config.Endpoint.InternalIP, config.Endpoint.Port)),
		zap.String("external_endpoint", endpointString(config.Endpoint.ExternalIP, config.Endpoint.Port)),
		zap.Duration("ping_rtt", pingRTT),
		zap.Int("ping_attempts", pingAttempts),
		zap.Bool("validation_skipped", validationSkipped),
	)
}

// endpointString is ip:port, or "" when there is no ip (a nil net.IP prints "<nil>").
func endpointString(ip net.IP, port uint16) string {
	if ip == nil {
		return ""
	}
	return fmt.Sprintf("%s:%d", ip, port)
}
