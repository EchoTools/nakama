package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	rtapi "buf.build/gen/go/echotools/nevr-api/protocolbuffers/go/gameservice/v1"
	"github.com/bwmarrin/discordgo"
	"github.com/go-redis/redis"
	"github.com/gofrs/uuid/v5"

	nkrtapi "github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/heroiclabs/nakama/v3/social"
)

var dg *discordgo.Session

var unrequireMessage = evr.NewSTcpConnectionUnrequireEvent()

var globalMatchmaker = atomic.NewPointer[LocalMatchmaker](nil)
var globalAppBot = atomic.NewPointer[DiscordAppBot](nil)
var globalLobbyBuilder = atomic.NewPointer[LobbyBuilder](nil)
var globalSkillBasedMatchmaker = atomic.NewPointer[SkillBasedMatchmaker](nil)
var globalEarlyQuitMessageTrigger = atomic.NewPointer[SNSEarlyQuitMessageTrigger](nil)
var globalEventDispatcher = atomic.NewPointer[EventDispatcher](nil)
var globalMongoClient = atomic.NewPointer[mongo.Client](nil)

const (
	matchHistoryCleanupInterval = 1 * time.Hour
	matchHistoryRetention       = 4 * time.Hour
)

type EvrPipeline struct {
	sync.RWMutex
	ctx context.Context

	// cloudflareRanges is the trusted-proxy list for CF-Connecting-IP; nil trusts nothing.
	cloudflareRanges *CloudflareRanges

	node              string
	broadcasterUserID string // The userID used for broadcaster connections
	internalIP        net.IP
	externalIP        net.IP // Server's external IP for external connections

	logger  *zap.Logger
	db      *sql.DB
	config  Config
	version string

	// Party-follow poll timing. Zero means use the package defaults
	// (pollFollowIntervalDefault / pollFollowMaxDurationDefault). Overridable in
	// tests to avoid multi-second real waits.
	pollFollowInterval    time.Duration
	pollFollowMaxDuration time.Duration

	// loadoutNK overrides the NakamaModule the legacy save-loadout path uses in
	// tests; nil means p.nk. Production never sets it.
	loadoutNK runtime.NakamaModule

	// Party formation timing. Zero means use the package defaults
	// (partyFormationTimeoutDefault / partyFormationPollIntervalDefault).
	// Overridable in tests to avoid multi-second real waits.
	partyFormationTimeout      time.Duration
	partyFormationPollInterval time.Duration

	// lobbyErrorAudit posts a failed lobby session request to the guild's error channel. Nil means
	// appBot.LogUserErrorMessage (postLobbyErrorAudit); overridable in tests.
	lobbyErrorAudit func(ctx context.Context, groupID, message string) error

	sessionRegistry SessionRegistry
	runtime         *Runtime
	nk              *RuntimeGoNakamaModule
	runtimeLogger   runtime.Logger

	discordCache *DiscordIntegrator
	appBot       *DiscordAppBot

	userRemoteLogJournalRegistry *UserLogJouralRegistry
	guildGroupRegistry           *GuildGroupRegistry
	ipInfoCache                  *IPInfoCache

	placeholderEmail string
	linkDeviceURL    string

	messageCache            *MapOf[string, evr.Message]
	earlyQuitMessageTrigger *SNSEarlyQuitMessageTrigger

	spamTracker *SpamTracker

	// The find request in flight on each session (beginLobbySessionRequest).
	lobbyFinds lobbyFindsInFlight

	// SNS Party system — ephemeral maps for protocol bridging
	snsPartyIDToUUID  *MapOf[uint64, uuid.UUID]
	snsPartyUUIDToID  *MapOf[uuid.UUID, uint64]
	snsPartyIDCounter atomic.Uint64
	evrUUIDToUserID   *MapOf[uuid.UUID, uuid.UUID] // EvrId.UUID() -> Nakama user UUID
	snsPartyInvites   *MapOf[uuid.UUID, *snsPartyInviteList]
	snsPartyPolicies  *MapOf[uuid.UUID, uint8] // SNS party join policy, absent = everyone
	snsPartyData      *MapOf[uuid.UUID, *snsPartyDataState]
	partyRoster       *PartyRosterStore  // persisted shadow of SNS parties; nil records nothing
	friendPush        friendPresencePush // pushes a user's presence to their friends when it changes

	remoteLogSem chan struct{} // limits concurrent RemoteLogSet processing

	loginAttemptCache   LoginAttemptCache
	pingDiscoveryConfig PingDiscoveryConfig
}

type ctxDiscordBotTokenKey struct{}

func NewEvrPipeline(logger *zap.Logger, startupLogger *zap.Logger, db *sql.DB, protojsonMarshaler *protojson.MarshalOptions, protojsonUnmarshaler *protojson.UnmarshalOptions, config Config, version string, socialClient *social.Client, storageIndex StorageIndex, leaderboardScheduler LeaderboardScheduler, leaderboardCache LeaderboardCache, leaderboardRankCache LeaderboardRankCache, sessionRegistry SessionRegistry, sessionCache SessionCache, statusRegistry StatusRegistry, matchRegistry MatchRegistry, matchmaker Matchmaker, tracker Tracker, router MessageRouter, streamManager StreamManager, metrics Metrics, pipeline *Pipeline, _runtime *Runtime) *EvrPipeline {
	nk := _runtime.nk
	globalMatchmaker.Store(matchmaker.(*LocalMatchmaker))

	// Add the bot token to the context
	vars := config.GetRuntime().Environment
	ctx := context.WithValue(context.Background(), ctxDiscordBotTokenKey{}, vars["DISCORD_BOT_TOKEN"])
	ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_ENV, vars)

	// Load the global settings
	if _, err := ServiceSettingsLoad(ctx, NewRuntimeGoLogger(logger), nk); err != nil {
		logger.Fatal("Failed to load global settings", zap.Error(err))
	}

	// Load (or initialize) the XP progression table from storage
	if _, err := XPProgressionLoad(ctx, NewRuntimeGoLogger(logger), nk); err != nil {
		logger.Fatal("Failed to load XP progression table", zap.Error(err))
	}

	go func() {

		interval := 30 * time.Second
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case <-ticker.C:
				if _, err := ServiceSettingsLoad(ctx, NewRuntimeGoLogger(logger), nk); err != nil {
					logger.Error("Failed to load global settings", zap.Error(err))
				}
			}
		}
	}()

	botToken, ok := ctx.Value(ctxDiscordBotTokenKey{}).(string)
	if !ok {
		logger.Fatal("Bot token is not set in context")
		return nil
	}

	var err error
	if botToken != "" {
		dg, err = discordgo.New("Bot " + botToken)
		if err != nil {
			logger.Error("Unable to create bot")
		}
		dg.StateEnabled = true

		// Gate all Discord REST calls through a concurrency-limiting
		// semaphore to prevent goroutine pileup during rate-limit storms.
		restLimiter := newDiscordRESTLimiter(dg.Client.Transport)
		restLimiter.logger = NewRuntimeGoLogger(logger)
		dg.Client.Transport = restLimiter
	}

	runtimeLogger := NewRuntimeGoLogger(logger)
	guildGroupRegistry := NewGuildGroupRegistry(ctx, runtimeLogger, nk, db)

	lobbyBuilder := NewLobbyBuilder(logger, nk, sessionRegistry, matchRegistry, tracker, metrics)
	matchmaker.OnMatchedEntries(lobbyBuilder.handleMatchedEntries)

	// Store the lobby builder globally
	globalLobbyBuilder.Store(lobbyBuilder)

	// Connect skill-based matchmaker to lobby builder for post-matchmaker backfill
	if sbmm := globalSkillBasedMatchmaker.Load(); sbmm != nil {
		lobbyBuilder.SetSkillBasedMatchmaker(sbmm)
		logger.Info("SkillBasedMatchmaker connected to LobbyBuilder")
	} else {
		logger.Warn("SkillBasedMatchmaker not initialized, post-matchmaker backfill disabled")
	}

	userRemoteLogJournalRegistry := NewUserRemoteLogJournalRegistry(ctx, logger, nk, sessionRegistry)

	// Connect to the redis server
	var redisClient *redis.Client
	if vars["REDIS_URI"] != "" {
		redisClient, err = connectRedis(ctx, vars["REDIS_URI"])
		if err != nil {
			logger.Fatal("Failed to connect to Redis", zap.Error(err))
		}
	}

	var providers []IPInfoProvider
	if redisClient != nil {
		if vars["IPQS_API_KEY"] != "" {
			ipqsClient, err := NewIPQSClient(logger, metrics, redisClient, vars["IPQS_API_KEY"])
			if err != nil {
				logger.Fatal("Failed to create IPQS client", zap.Error(err))
			}
			providers = append(providers, ipqsClient)
		}

		ipapiClient, err := NewIPAPIClient(logger, metrics, redisClient)
		if err != nil {
			logger.Fatal("Failed to create IPAPI client", zap.Error(err))
		}
		providers = append(providers, ipapiClient)

	}
	ipInfoCache, err := NewIPInfoCache(logger, metrics, providers...)
	if err != nil {
		logger.Fatal("Failed to create IP info cache", zap.Error(err))
	}

	var appBot *DiscordAppBot
	discordIntegrator := NewDiscordIntegrator(ctx, logger, config, metrics, nk, db, dg, guildGroupRegistry)
	discordIntegrator.Start()
	globalGuildPermissionSource.Store(&guildPermissionSourceBox{src: discordIntegrator})

	appBot, err = NewDiscordAppBot(ctx, runtimeLogger, nk, db, metrics, pipeline, config, discordIntegrator, statusRegistry, dg, ipInfoCache, guildGroupRegistry)
	if err != nil {
		logger.Error("Failed to create app bot", zap.Error(err))

	}
	// Store the app bot in a global variable for later use
	globalAppBot.Store(appBot) // TODO: This is a temporary solution, we should refactor this to avoid global state

	// Add a once handler to wait for the bot to connect
	readyCh := make(chan struct{})
	dg.AddHandlerOnce(func(s *discordgo.Session, r *discordgo.Ready) {
		close(readyCh)
	})

	if err = dg.Open(); err != nil {
		logger.Fatal("Failed to open discord bot connection: %w", zap.Error(err))
	}

	select {
	case <-readyCh:
		logger.Info("Discord bot is ready")
	case <-time.After(10 * time.Second):
		logger.Fatal("Discord bot is not ready after 10 seconds")
	}

	internalIP, externalIP, err := DetermineServiceIPs(ctx)
	if err != nil {
		logger.Fatal("Unable to determine service IPs", zap.Error(err))
	}

	evrPipeline := &EvrPipeline{
		ctx:     ctx,
		node:    config.GetName(),
		logger:  logger,
		db:      db,
		config:  config,
		version: version,

		sessionRegistry: sessionRegistry,
		runtime:         _runtime,
		nk:              nk.(*RuntimeGoNakamaModule),
		runtimeLogger:   runtimeLogger,

		discordCache: discordIntegrator,
		appBot:       appBot,
		internalIP:   internalIP,
		externalIP:   externalIP,

		userRemoteLogJournalRegistry: userRemoteLogJournalRegistry,
		guildGroupRegistry:           guildGroupRegistry,
		ipInfoCache:                  ipInfoCache,

		placeholderEmail: config.GetRuntime().Environment["PLACEHOLDER_EMAIL_DOMAIN"],
		linkDeviceURL:    config.GetRuntime().Environment["LINK_DEVICE_URL"],

		messageCache: &MapOf[string, evr.Message]{},

		spamTracker: NewSpamTracker(ctx, logger, nk),

		snsPartyIDToUUID: &MapOf[uint64, uuid.UUID]{},
		snsPartyUUIDToID: &MapOf[uuid.UUID, uint64]{},
		evrUUIDToUserID:  &MapOf[uuid.UUID, uuid.UUID]{},
		snsPartyInvites:  &MapOf[uuid.UUID, *snsPartyInviteList]{},
		snsPartyPolicies: &MapOf[uuid.UUID, uint8]{},
		partyRoster:      NewPartyRosterStore(nk),
		snsPartyData:     &MapOf[uuid.UUID, *snsPartyDataState]{},

		remoteLogSem: make(chan struct{}, 16), // max 16 concurrent RemoteLogSet processors

		loginAttemptCache:   NewLocalLoginAttemptCache(),
		pingDiscoveryConfig: LoadPingDiscoveryConfig(vars),
	}

	// Trusted-proxy ranges for CF-Connecting-IP. Start loads the stored list before
	// returning, so it is in force before the API server accepts a connection.
	evrPipeline.cloudflareRanges = NewCloudflareRangesFromNakama(logger, nk)
	evrPipeline.cloudflareRanges.Start(ctx)

	// The CDN level manifest refreshes in the background; a level lookup only reads the last snapshot.
	if m, ok := customLevelManifest.(*LevelManifest); ok {
		m.Start(ctx, NewRuntimeGoLogger(logger))
	}

	// Create and store the early quit message trigger for sending SNS messages to players
	earlyQuitMessageTrigger := NewSNSEarlyQuitMessageTrigger(evrPipeline, logger, nk, db)
	evrPipeline.earlyQuitMessageTrigger = earlyQuitMessageTrigger
	globalEarlyQuitMessageTrigger.Store(earlyQuitMessageTrigger)

	// Start the penalty expiry scheduler to monitor and send penalty expiry notifications
	earlyQuitMessageTrigger.StartLockoutExpiryScheduler(context.Background())

	evrPipeline.startMatchHistoryCleanup(ctx)
	startInviteCodeCleanup(ctx, logger, nk)

	return evrPipeline
}

func (p *EvrPipeline) startMatchHistoryCleanup(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(matchHistoryCleanupInterval)
		defer ticker.Stop()

		for {
			if err := p.cleanupOrphanedMatchHistory(ctx); err != nil {
				p.logger.Warn("failed to cleanup orphaned match history", zap.Error(err))
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (p *EvrPipeline) cleanupOrphanedMatchHistory(ctx context.Context) error {
	cutoff := time.Now().Add(-matchHistoryRetention)
	cursor := ""

	for {
		objects, nextCursor, err := p.nk.StorageList(ctx, SystemUserID, uuid.Nil.String(), MatchHistoryStorageCollection, 100, cursor)
		if err != nil {
			return fmt.Errorf("failed to list match history objects: %w", err)
		}

		for _, obj := range objects {
			if obj == nil || obj.CreateTime == nil {
				continue
			}
			if obj.CreateTime.AsTime().After(cutoff) {
				continue
			}

			if err := p.nk.StorageDelete(ctx, []*runtime.StorageDelete{{
				Collection: MatchHistoryStorageCollection,
				Key:        obj.Key,
				UserID:     obj.UserId,
			}}); err != nil {
				p.logger.Warn("failed deleting orphaned match history object", zap.String("key", obj.Key), zap.Error(err))
			}
		}

		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	return nil
}

func DetermineServiceIPs(ctx context.Context) (intIP net.IP, extIP net.IP, err error) {

	if vars, ok := ctx.Value(runtime.RUNTIME_CTX_ENV).(map[string]string); ok {
		// Check if the internal IP is set in the environment
		if ip := vars["IP_ADDRESS_INTERNAL"]; ip != "" {
			intIP = net.ParseIP(ip)
			if intIP == nil {
				return nil, nil, fmt.Errorf("invalid internal IP from environment: %s", ip)
			}
		}

		if ip := vars["IP_ADDRESS_EXTERNAL"]; ip != "" {
			extIP = net.ParseIP(ip)
			if extIP == nil {
				return nil, nil, fmt.Errorf("invalid external IP from environment: %s", ip)
			}
		}
	}

	if intIP == nil {
		intIP, err = DetermineLocalIPAddress()
		if err != nil {
			return nil, nil, fmt.Errorf("unable to determine internal IP: %w", err)
		}
	}

	if extIP == nil {
		extIP, err = DetermineExternalIPAddress()
		if err != nil {
			return nil, nil, fmt.Errorf("unable to determine external IP: %w", err)
		}
	}

	return intIP, extIP, nil
}

func (p *EvrPipeline) Stop() {
	p.cloudflareRanges.Stop()
	if m, ok := customLevelManifest.(*LevelManifest); ok {
		m.Stop()
	}
	if p.earlyQuitMessageTrigger != nil {
		p.earlyQuitMessageTrigger.Stop()
	}
}

func (p *EvrPipeline) MessageCacheStore(key string, message evr.Message, ttl time.Duration) {
	p.messageCache.Store(key, message)
	time.AfterFunc(ttl, func() {
		p.messageCache.Delete(key)
	})
}

func (p *EvrPipeline) MessageCacheLoad(key string) evr.Message {
	if message, ok := p.messageCache.Load(key); ok {
		return message
	}
	return nil
}

func (p *EvrPipeline) ProcessRequestEVR(logger *zap.Logger, session Session, in evr.Message) bool {

	// Handle legacy messages

	var envelope *rtapi.Envelope

	switch msg := in.(type) {
	// EVR Encapsulated Protobuf message (NEVR protocol)

	case *evr.NEVRProtobufJSONMessageV1:
		envelope = &rtapi.Envelope{}
		err := protojson.Unmarshal(msg.Payload, envelope)
		if err != nil {
			logger.Error("Failed to unmarshal protobuf message", zap.String("format", "json"), zap.Error(err), zap.String("data", string(msg.Payload)))
			return false
		}

	case *evr.NEVRProtobufMessageV1:
		envelope = &rtapi.Envelope{}
		err := proto.Unmarshal(msg.Payload, envelope)
		if err != nil {
			logger.Error("Failed to unmarshal protobuf message", zap.String("format", "binary"), zap.Error(err), zap.Binary("data", msg.Payload))
			return false
		}

	}

	if envelope == nil {
		// Handle legacy messages that are not encapsulated in NEVR protobuf messages
		switch msg := in.(type) {
		case *evr.BroadcasterRegistrationRequest: // Legacy message
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_GameServerRegistration{
					GameServerRegistration: &rtapi.GameServerRegistrationMessage{
						ServerId:          msg.ServerID,
						InternalIpAddress: msg.InternalIP.String(),
						Port:              uint32(msg.Port),
						Region:            uint64(msg.Region),
						VersionLock:       uint64(msg.VersionLock),
					},
				},
			}
		case *evr.GameServerJoinAttempt: // Legacy message
			matchID, _, err := GameServerBySessionID(p.nk, session.ID())
			if err != nil {
				logger.Error("Failed to get broadcaster's match by session ID", zap.Error(err))
				return true
			}
			entrantIDStrs := make([]string, 0, len(msg.EntrantIDs))
			for _, id := range msg.EntrantIDs {
				entrantIDStrs = append(entrantIDStrs, id.String())
			}
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_LobbyEntrantConnected{
					LobbyEntrantConnected: &rtapi.LobbyEntrantsConnectedMessage{
						LobbySessionId: matchID.UUID.String(),
						EntrantIds:     entrantIDStrs,
					},
				},
			}
		case *evr.GameServerPlayerRemoved: // Legacy message
			matchID, _, err := GameServerBySessionID(p.nk, session.ID())
			if err != nil {
				logger.Error("Failed to get broadcaster's match by session ID", zap.Error(err))
				return true
			}
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_LobbyEntrantRemoved{
					LobbyEntrantRemoved: &rtapi.LobbyEntrantRemovedMessage{
						LobbySessionId: matchID.UUID.String(),
						EntrantId:      msg.EntrantID.String(),
					},
				},
			}
		case *evr.BroadcasterPlayerSessionsLocked: // Legacy message
			matchID, _, err := GameServerBySessionID(p.nk, session.ID())
			if err != nil {
				logger.Error("Failed to get broadcaster's match by session ID", zap.Error(err))
				return true
			}
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_LobbySessionEvent{
					LobbySessionEvent: &rtapi.LobbySessionEventMessage{
						LobbySessionId: matchID.UUID.String(),
						Code:           int32(rtapi.LobbySessionEventMessage_CODE_LOCKED),
					},
				},
			}
		case *evr.BroadcasterPlayerSessionsUnlocked: // Legacy message
			matchID, _, err := GameServerBySessionID(p.nk, session.ID())
			if err != nil {
				logger.Error("Failed to get broadcaster's match by session ID", zap.Error(err))
				return true
			}
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_LobbySessionEvent{
					LobbySessionEvent: &rtapi.LobbySessionEventMessage{
						LobbySessionId: matchID.UUID.String(),
						Code:           int32(rtapi.LobbySessionEventMessage_CODE_UNLOCKED),
					},
				},
			}
		case *evr.BroadcasterSessionEnded: // Legacy message
			matchID, _, err := GameServerBySessionID(p.nk, session.ID())
			if err != nil {
				logger.Error("Failed to get broadcaster's match by session ID", zap.Error(err))
				return true
			}
			envelope = &rtapi.Envelope{
				Message: &rtapi.Envelope_LobbySessionEvent{
					LobbySessionEvent: &rtapi.LobbySessionEventMessage{
						LobbySessionId: matchID.UUID.String(),
						Code:           int32(rtapi.LobbySessionEventMessage_CODE_ENDED),
					},
				},
			}
		case *evr.GameServerSaveLoadoutRequest: // Custom - loadout update from game server
			logger.Info("Received save loadout request from game server",
				zap.String("evr_id", msg.EvrID.String()),
				zap.Int32("loadout_number", msg.LoadoutNumber))
			// Process the loadout update directly without converting to protobuf
			if err := p.gameServerSaveLoadoutRequest(session.Context(), logger, session, msg); err != nil {
				logger.Error("Failed to process save loadout request", zap.Error(err))
			}
			return true
		}
	}
	if envelope != nil {
		// Enforce authentication for protobuf messages (same gate as legacy messages below).
		if session.UserID().IsNil() {
			logger.Warn("Received protobuf message from unauthenticated session, rejecting")
			return false
		}
		// This is a legacy message that has been converted to a protobuf message
		if err := p.ProcessProtobufRequest(logger, session, envelope); err != nil {
			logger.Error("Failed to process protobuf message", zap.Any("envelope", envelope), zap.Error(err))
			return false
		}
		return true
	}

	var pipelineFn func(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error

	isAuthenticationRequired := true

	switch in.(type) {

	// Config service
	case *evr.ConfigRequest:
		isAuthenticationRequired = false
		pipelineFn = p.configRequest

	// Transaction (IAP) service (unused)
	case *evr.ReconcileIAP:
		isAuthenticationRequired = false
		pipelineFn = p.reconcileIAP
	case *evr.SNSPurchaseItems:
		// Arrives on the transaction connection, which has no login.
		isAuthenticationRequired = false
		pipelineFn = p.purchaseItems

	// Login/Profile Service
	case *evr.RemoteLogSet:
		isAuthenticationRequired = false
		pipelineFn = p.remoteLogSetv3
	case *evr.LoginRequest:
		isAuthenticationRequired = false
		pipelineFn = p.loginRequest
	case *evr.DocumentRequest:
		pipelineFn = p.documentRequest
	case *evr.LoggedInUserProfileRequest:
		pipelineFn = p.loggedInUserProfileRequest
	case *evr.ChannelInfoRequest:
		pipelineFn = p.channelInfoRequest
	case *evr.UpdateClientProfile:
		pipelineFn = p.updateClientProfileRequest
	case *evr.OtherUserProfileRequest:
		pipelineFn = p.otherUserProfileRequest
	case *evr.UserServerProfileUpdateRequest: // Broadcaster only via it's login connection
		pipelineFn = p.userServerProfileUpdateRequest
	case *evr.GenericMessage:
		pipelineFn = p.genericMessage

	// Matchmaker service
	case *evr.LobbyFindSessionRequest:
		pipelineFn = p.lobbySessionRequest
	case *evr.LobbyCreateSessionRequest:
		pipelineFn = p.lobbySessionRequest
	case *evr.LobbyJoinSessionRequest:
		pipelineFn = p.lobbySessionRequest
	case *evr.LobbyMatchmakerStatusRequest:
		pipelineFn = p.lobbyMatchmakerStatusRequest
	case *evr.LobbyPingResponse:
		pipelineFn = p.lobbyPingResponse
	case *evr.LobbyPlayerSessionsRequest:
		pipelineFn = p.lobbyPlayerSessionsRequest
	case *evr.LobbyPendingSessionCancel:
		pipelineFn = p.lobbyPendingSessionCancel

	// SNS Party service
	case *evr.SNSPartyCreateRequest:
		pipelineFn = p.snsPartyCreateRequest
	case *evr.SNSPartyJoinRequest:
		pipelineFn = p.snsPartyJoinRequest
	case *evr.SNSPartyLeaveRequest:
		pipelineFn = p.snsPartyLeaveRequest
	case *evr.SNSPartySendInviteRequest:
		pipelineFn = p.snsPartySendInviteRequest
	case *evr.SNSPartySetJoinPolicyRequest:
		pipelineFn = p.snsPartySetJoinPolicyRequest
	case *evr.SNSPartyDataUpdateRequest:
		pipelineFn = p.snsPartyDataUpdateRequest
	case *evr.SNSPartyLockRequest:
		pipelineFn = p.snsPartyLockRequest
	case *evr.SNSPartyUnlockRequest:
		pipelineFn = p.snsPartyUnlockRequest
	case *evr.SNSPartyKickRequest:
		pipelineFn = p.snsPartyKickRequest
	case *evr.SNSPartyPassOwnershipRequest:
		pipelineFn = p.snsPartyPassOwnershipRequest
	case *evr.SNSPartyRespondToInviteRequest:
		pipelineFn = p.snsPartyRespondToInviteRequest
	case *evr.SNSPartyUpdateRequest:
		pipelineFn = p.snsPartyUpdateRequest
	case *evr.SNSPartyUpdateMemberRequest:
		pipelineFn = p.snsPartyUpdateMemberRequest
	case *evr.SNSPartyInviteListRefreshRequest:
		pipelineFn = p.snsPartyInviteListRefreshRequest

	// SNS Friends service
	case *evr.SNSFriendListSubscribeRequest:
		pipelineFn = p.snsFriendListSubscribeRequest
	case *evr.SNSFriendListRefreshRequest:
		pipelineFn = p.snsFriendListRefreshRequest
	case *evr.SNSRecentlyMetRefreshRequest:
		pipelineFn = p.snsRecentlyMetRefreshRequest
	case *evr.SNSFriendInviteRequest:
		pipelineFn = p.snsFriendInviteRequest
	case *evr.SNSFriendAcceptRequest:
		pipelineFn = p.snsFriendAcceptRequest
	case *evr.SNSFriendRemoveRequest:
		pipelineFn = p.snsFriendRemoveRequest

	default:
		pipelineFn = func(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
			logger.Warn("Received unhandled message", zap.Any("message", in))
			return nil
		}
	}

	if isAuthenticationRequired && session.UserID().IsNil() {

		// set/validate the login session
		if idmessage, ok := in.(evr.LoginIdentifier); ok {

			if idmessage.GetLoginSessionID().IsNil() {
				logger.Error("Login session ID is nil")
				return false
			}

			params, ok := LoadParams(session.Context())
			if !ok {
				logger.Error("Failed to get lobby parameters")
				return false
			}

			loginSession := params.loginSession
			if loginSession == nil {
				switch idmessage.(type) {
				case evr.LobbySessionRequest:
					// associate lobby session with login session
					// If the message is an identifying message, validate the session and evr id.
					ws, ok := session.(*sessionWS)
					if !ok {
						logger.Error("Session is not a WebSocket session")
						return false
					}
					if err := LobbySession(ws, p.sessionRegistry, idmessage.GetLoginSessionID()); err != nil {
						logger.Error("Invalid session", zap.Error(err))
						// Disconnect the client if the session is invalid.
						return false
					}
				default:
					logger.Error("Login session not found", zap.String("login_session_id", idmessage.GetLoginSessionID().String()))
					return false
				}
			} else if !loginSession.id.IsNil() && loginSession.id != idmessage.GetLoginSessionID() {
				// If the ID message is not associated with the current session, log the error and return.
				logger.Error("mismatched login session id", zap.String("login_session_id", idmessage.GetLoginSessionID().String()), zap.String("login_session_id", loginSession.id.String()))
				return false
			}

		}

		// Set/validate the XPI
		if xpimessage, ok := in.(evr.XPIdentifier); ok {

			params, ok := LoadParams(session.Context())
			if !ok {
				logger.Error("Failed to get lobby parameters")
				return false
			}

			if !params.xpID.Equals(xpimessage.GetEvrID()) {
				logger.Error("mismatched evr id", zap.String("evrid", xpimessage.GetEvrID().String()), zap.String("evrid2", params.xpID.String()))
				return false
			}
		}

		// If the session is not authenticated, log the error and return.
		if session != nil && session.UserID() == uuid.Nil {

			logger.Debug("Received unauthenticated message", zap.Any("message", in))

			// Send an unrequire
			if err := SendEVRMessages(session, false, unrequireMessage); err != nil {
				logger.Error("Failed to send unrequire message", zap.Error(err))
				return false
			}

			return true
		}
	}

	if params, ok := LoadParams(session.Context()); ok && !params.xpID.IsNil() {
		logger = logger.With(zap.String("uid", session.UserID().String()), zap.String("sid", session.ID().String()), zap.String("username", session.Username()), zap.String("evrid", params.xpID.String()))
	}

	ws, ok := session.(*sessionWS)
	if !ok {
		logger.Error("Session is not a WebSocket session")
		return false
	}
	// A tablet party action moves the player off any party group code, at this one entry point for
	// every SNS party request. A failure is logged and the action still runs: the group is a bias for
	// matchmaking, and the party action itself must not fail on it.
	applyTabletPartyGroup(session.Context(), logger, p.nk, session.UserID(), in)
	if err := pipelineFn(session.Context(), logger, ws, in); err != nil {
		// Unwrap the error
		logger.Error("Pipeline error", zap.Error(err))
		// TODO: Handle errors and close the connection
	}
	// Keep the connection open, otherwise the client will display "service unavailable"
	return true
}

// Process outgoing protobuf envelopes and translate them to Evr messages
func ProcessOutgoing(logger *zap.Logger, session *sessionWS, in *nkrtapi.Envelope) ([]evr.Message, error) {
	p := session.evrPipeline

	switch in.Message.(type) {

	case *nkrtapi.Envelope_StreamData:
		// EVR binary protocol data
		payload := []byte(in.GetStreamData().GetData())
		if bytes.HasPrefix(payload, evr.MessageMarker) {
			return nil, session.SendBytes(payload, true)
		}

	case *nkrtapi.Envelope_MatchData:
		// EVR binary protocol data
		if in.GetMatchData().GetOpCode() == OpCodeEVRPacketData {
			return nil, session.SendBytes(in.GetMatchData().GetData(), true)
		}

	case *nkrtapi.Envelope_PartyData:
		partyData := in.GetPartyData()
		switch partyData.GetOpCode() {
		case OpPartyMatchJoined:
			matchID, err := MatchIDFromString(string(partyData.GetData()))
			if err != nil || matchID.IsNil() {
				logger.Warn("Received invalid match ID in party data",
					zap.Error(err),
					zap.Int64("op_code", partyData.GetOpCode()),
					zap.String("from_user", partyData.GetPresence().GetUsername()),
					zap.Int("data_len", len(partyData.GetData())),
				)
				return nil, nil
			}
			logger.Info("Party member received match join notification",
				zap.String("match_id", matchID.String()),
				zap.String("from", partyData.GetPresence().GetUsername()),
			)
			// The actual match join will be handled by the party follow system.
			// This is a notification that the leader has joined a match.
		default:
			logger.Debug("Suppressing unhandled PartyData opcode for EVR client",
				zap.Int64("op_code", partyData.GetOpCode()),
				zap.String("from_user", partyData.GetPresence().GetUsername()),
			)
		}
		// Suppress PartyData from reaching EVR client.
		return nil, nil
	}

	params, ok := LoadParams(session.Context())
	if !ok {
		logger.Error("Failed to get lobby parameters")
		return nil, nil
	}

	// DM the user on discord
	if !strings.HasPrefix(session.Username(), "broadcaster:") && params.relayOutgoing {
		content := ""
		switch msg := in.Message.(type) {
		case *nkrtapi.Envelope_StreamData:

			discordMessage := struct {
				Stream  *nkrtapi.Stream       `json:"stream"`
				Sender  *nkrtapi.UserPresence `json:"sender"`
				Content json.RawMessage       `json:"content"`
			}{
				msg.StreamData.Stream,
				msg.StreamData.Sender,
				json.RawMessage(msg.StreamData.Data),
			}

			if msg.StreamData.Stream.Mode == int32(SessionFormatJson) {
				data, err := json.MarshalIndent(discordMessage, "", "  ")
				if err != nil {
					logger.Error("Failed to marshal stream data", zap.Error(err))
				} else {
					content = fmt.Sprintf("```json\n%s\n```", data)
				}
			}

		case *nkrtapi.Envelope_Error:

			// Json the message
			data, err := json.MarshalIndent(in.GetError(), "", "  ")
			if err != nil {
				logger.Error("Failed to marshal error", zap.Error(err))
			} else {
				content = string("```json\n" + string(data) + "\n```")
			}

		case *nkrtapi.Envelope_StatusPresenceEvent, *nkrtapi.Envelope_MatchPresenceEvent, *nkrtapi.Envelope_StreamPresenceEvent:

			// Json the message
			data, _ := json.MarshalIndent(in.GetMessage(), "", "  ")
			content = string("```json\n" + string(data) + "\n```")

		case *nkrtapi.Envelope_Party:
			discordIDs := make([]string, 0)
			leader := in.GetParty().GetLeader()
			userIDs := make([]string, 0)

			// Put leader first
			if leader != nil {
				userIDs = append(userIDs, leader.GetUserId())
			}
			for _, m := range in.GetParty().GetPresences() {
				if m.GetUserId() == leader.GetUserId() {
					continue
				}
				userIDs = append(userIDs, m.GetUserId())
			}
			partyGroupName := ""
			var err error
			for _, userID := range userIDs {
				if partyGroupName == "" {
					partyGroupName, err = GetLobbyGroupID(session.Context(), session.pipeline.db, userID)
					if err != nil {
						logger.Warn("Failed to get party group ID", zap.Error(err))
					}
				}
				if discordID, err := GetDiscordIDByUserID(session.Context(), session.pipeline.db, userID); err != nil {
					logger.Warn("Failed to get discord ID", zap.Error(err))
					discordIDs = append(discordIDs, userID)
				} else {
					discordIDs = append(discordIDs, fmt.Sprintf("<@%s>", discordID))
				}
			}

			content = fmt.Sprintf("Active party `%s`: %s", partyGroupName, strings.Join(discordIDs, ", "))

		case *nkrtapi.Envelope_PartyLeader:
			if discordID, err := GetDiscordIDByUserID(session.Context(), session.pipeline.db, in.GetPartyLeader().GetPresence().GetUserId()); err != nil {
				logger.Warn("Failed to get discord ID", zap.Error(err))
				content = fmt.Sprintf("Party leader: %s", in.GetPartyLeader().GetPresence().GetUsername())
			} else {
				content = fmt.Sprintf("New party leader: <@%s>", discordID)
			}

		case *nkrtapi.Envelope_PartyJoinRequest:

		case *nkrtapi.Envelope_PartyPresenceEvent:
			event := in.GetPartyPresenceEvent()
			joins := make([]string, 0)

			for _, join := range event.GetJoins() {
				if join.GetUserId() != session.UserID().String() {
					if discordID, err := GetDiscordIDByUserID(session.Context(), session.pipeline.db, join.GetUserId()); err != nil {
						logger.Warn("Failed to get discord ID", zap.Error(err))
						joins = append(joins, join.GetUsername())
					} else {
						joins = append(joins, fmt.Sprintf("<@%s>", discordID))
					}
				}
			}
			leaves := make([]string, 0)
			for _, leave := range event.GetLeaves() {
				if discordID, err := GetDiscordIDByUserID(session.Context(), session.pipeline.db, leave.GetUserId()); err != nil {
					logger.Warn("Failed to get discord ID", zap.Error(err))
					leaves = append(leaves, leave.GetUsername())
				} else {
					leaves = append(leaves, fmt.Sprintf("<@%s>", discordID))
				}
			}

			if len(joins) > 0 {
				content += fmt.Sprintf("Party join: %s\n", strings.Join(joins, ", "))
			}
			if len(leaves) > 0 {
				content += fmt.Sprintf("Party leave: %s\n", strings.Join(leaves, ", "))
			}

		default:
			if data, err := json.MarshalIndent(in.GetMessage(), "", "  "); err != nil {
				logger.Error("Failed to marshal message", zap.Error(err))
			} else if len(data) > 2000 {
				content = "Message too long to display"
			} else if len(data) > 0 {
				content = string("```json\n" + string(data) + "\n```")
			}
		}

		if content != "" {
			if dg := p.discordCache.dg; dg == nil {
				// No discord bot
			} else if discordID, err := GetDiscordIDByUserID(session.Context(), session.pipeline.db, session.UserID().String()); err != nil {
				logger.Warn("Failed to get discord ID", zap.Error(err))
			} else if channel, err := dg.UserChannelCreate(discordID); err != nil {
				logger.Warn("Failed to create DM channel", zap.Error(err))
			} else {

				// Limit the entire size of the message to 4k bytes
				if len(content) > 4000 {
					content = content[:4000]
				}

				// If the message is over 1800 bytes, then send it in chunks. just split it into 1800 byte chunks
				if len(content) > 1800 {
					for i := 0; i < len(content); i += 1800 {
						max := min(i+1800, len(content))
						if _, err = dg.ChannelMessageSend(channel.ID, content[i:max]); err != nil {
							logger.Warn("Failed to send message to user", zap.Error(err))
						}
					}
				} else {
					if _, err = dg.ChannelMessageSend(channel.ID, content); err != nil {
						logger.Warn("Failed to send message to user", zap.Error(err))
					}
				}
			}
		}
	}
	return nil, nil
}

func (p *EvrPipeline) ProcessProtobufRequest(logger *zap.Logger, session Session, in *rtapi.Envelope) error {
	if in.Message == nil {
		return fmt.Errorf("received empty protobuf message")
	}

	var pipelineFn func(logger *zap.Logger, session *sessionWS, in *rtapi.Envelope) error

	// Process the request based on its type
	switch in.Message.(type) {
	case *rtapi.Envelope_GameServerRegistration:
		pipelineFn = p.gameserverRegistrationRequest
	case *rtapi.Envelope_LobbyEntrantConnected:
		pipelineFn = p.lobbyEntrantConnected
	case *rtapi.Envelope_LobbySessionEvent:
		pipelineFn = p.lobbySessionEvent
	case *rtapi.Envelope_LobbyEntrantRemoved:
		pipelineFn = p.lobbyEntrantsRemove
	case *rtapi.Envelope_GameServerSaveLoadout:
		pipelineFn = p.gameServerSaveLoadoutProtoHandler
	default:
		// An unrecognized message type must not drop the connection (an error
		// here makes the session read loop close the game server's session).
		// Log it and keep the session, as the legacy path does.
		fields := []zap.Field{zap.String("message_type", fmt.Sprintf("%T", in.Message))}
		if session != nil {
			fields = append(fields,
				zap.String("sid", session.ID().String()),
				zap.String("uid", session.UserID().String()))
		}
		logger.Warn("Received unhandled protobuf message", fields...)
		return nil
	}

	ws, ok := session.(*sessionWS)
	if !ok {
		return fmt.Errorf("session is not a *sessionWS")
	}
	if err := pipelineFn(logger, ws, in); err != nil {
		logger.Error("Failed to process protobuf message", zap.Any("envelope", in), zap.Error(err))
		return err
	}
	return nil
}
