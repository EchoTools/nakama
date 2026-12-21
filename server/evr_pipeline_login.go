package server

import (
	"context"
	"encoding/json"

	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/muesli/reflow/wordwrap"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	DocumentStorageCollection = "GameDocuments"
)

type DeviceNotLinkedError struct {
	code        string
	botUsername string
}

func (e DeviceNotLinkedError) Error() string {
	return strings.Join([]string{
		fmt.Sprintf("Your Code is: >>> %s <<<", e.code),
		ServiceSettings().LinkInstructions,
	}, "\n")
}

func (e DeviceNotLinkedError) Is(target error) bool {
	_, ok := target.(DeviceNotLinkedError)
	return ok
}

type AccountDisabledError struct {
	message   string
	reportURL string
}

func (e AccountDisabledError) Error() string {
	return strings.Join([]string{
		"Account disabled by EchoVRCE Admins",
		e.message,
		"Report issues at " + e.reportURL,
	}, "\n")
}

func (e AccountDisabledError) Is(target error) bool {
	_, ok := target.(AccountDisabledError)
	return ok
}

// BlockedQuestVersionError refuses the login of a standalone Quest client on a nevr-runtime version the
// operator listed in blocked_quest_versions. Its message is what the player is shown.
type BlockedQuestVersionError struct {
	message string
}

func (e BlockedQuestVersionError) Error() string {
	return e.message
}

type NewLocationError struct {
	guildName   string
	code        string
	botUsername string
	useDMs      bool
}

// newLocationCheckNotRequired reports whether the new-location check is skipped for this login: the
// IP is already authorized, or the session proved its identity out of band. A session is
// authenticated when its websocket carried a valid token (session.userID is set by socket_ws.go) or
// when the login websocket itself was authenticated (params.IsWebsocketAuthenticated, set by
// NewSessionWS). Such a session has nothing further to prove by location, so a new IP does not
// refuse it. An unauthenticated login from a new IP returns false and is still checked.
//
// The skip for an authenticated session from a new IP is logged at Info. logger must already carry
// the xpid, as loginRequest arranges.
func newLocationCheckNotRequired(logger *zap.Logger, session *sessionWS, params *SessionParameters, ipAuthorized bool) bool {
	if ipAuthorized {
		return true
	}
	if !params.IsWebsocketAuthenticated && session.userID.IsNil() {
		return false
	}
	logger.Info("Skipped new-location check: session authenticated by token", zap.String("reason", "token_authenticated"))
	return true
}

// ipVerificationLocationError picks how to tell a player their IP is
// unverified, given whatever naming information was resolvable.
//
// It ALWAYS returns an error. There is no combination of inputs that admits
// the session: the guild name and bot username only choose the wording, and
// being unable to determine either is not evidence the IP is trustworthy. It
// is a function so the total behaviour can be tested directly -- the calling
// path needs a Discord gateway and is otherwise unreachable from a test.
func ipVerificationLocationError(guildName, botUsername, code string) NewLocationError {
	switch {
	case guildName != "":
		return NewLocationError{guildName: guildName, code: code}
	case botUsername != "":
		return NewLocationError{botUsername: botUsername, code: code}
	default:
		return NewLocationError{code: code}
	}
}

func (e NewLocationError) Error() string {
	if e.useDMs {
		// DM was successful
		return strings.Join([]string{
			"Please authorize this new location.",
			fmt.Sprintf("Check your Discord DMs from @%s.", e.botUsername),
			fmt.Sprintf("Select code >>> %s <<<", e.code),
		}, "\n")
	} else if e.guildName != "" {
		// DMs were blocked, Use the guild name if it's available
		return strings.Join([]string{
			"Authorize new location:",
			fmt.Sprintf("Go to %s, type /verify", e.guildName),
			fmt.Sprintf("When prompted, select code >>> %s <<<", e.code),
		}, "\n")
	} else if e.botUsername != "" {
		// DMs were blocked, Use the bot username if it's available
		return strings.Join([]string{
			"Authorize this new location by typing:",
			"/verify",
			fmt.Sprintf("and select code >>> %s <<< in a guild with the @%s bot.", e.code, e.botUsername),
		}, "\n")
	} else {
		// DMs were blocked, but no bot username was provided
		return "New location detected. Please contact EchoVRCE support."
	}
}

// loginRequest handles the login request from the client.
func (p *EvrPipeline) loginRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.LoginRequest)
	if !ok {
		return fmt.Errorf("expected *evr.LoginRequest, got %T", in)
	}

	if s := ServiceSettings(); s.DisableLoginMessage != "" {
		// The login is blocked: send the failure and stop. Without this return the handler went on to
		// log the player in and send LoginSuccess after the failure.
		if err := session.SendEvrUnrequire(evr.NewLoginFailure(request.XPID, "System is Temporarily Unavailable:\n"+s.DisableLoginMessage)); err != nil {
			// If there's an error, prefix it with the XPID
			return fmt.Errorf("failed to send LoginFailure: %w", err)
		}
		return nil
	}

	if request.Payload.IsEmpty() {
		return errors.New("login profile is empty")
	}

	// Start a timer to add to the metrics
	timer := time.Now()

	// Load the session parameters.
	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}

	// Set the basic parameters
	params.loginSession = session
	params.xpID = request.XPID
	params.loginPayload = &request.Payload

	logger = logger.With(zap.String("xpid", request.XPID.String()))

	// Process the login request and populate the session parameters.
	if err := p.processLoginRequest(ctx, logger, session, params); err != nil {

		discordID := ""
		username := ""
		if userID, err := GetUserIDByDeviceID(ctx, p.db, request.XPID.String()); err == nil {
			discordID = p.discordCache.UserIDToDiscordID(userID)
			if account, err := p.nk.AccountGetId(ctx, userID); err == nil && account != nil && account.GetUser() != nil {
				username = account.GetUser().GetUsername()
			}
		} else if !errors.Is(err, DeviceNotLinkedError{}) {
			logger.Debug("Failed to get user ID by device ID", zap.Error(err))
		}

		errMessage := formatLoginErrorMessage(request.XPID, username, discordID, err)

		return session.SendEvrUnrequire(evr.NewLoginFailure(request.XPID, errMessage))
	}

	StoreParams(ctx, params)
	logger.Info("Login client", loginClientLogFields(params)...)

	tags := buildLoginSuccessMetricTags(params, loginSystemFingerprintLimiter)

	p.nk.metrics.CustomCounter("login_success", tags, 1)
	p.nk.metrics.CustomTimer("login_process_latency", params.MetricsTags(), time.Since(timer))

	// Set the game settings based on the service settings
	gameSettings := evr.NewDefaultGameSettings()
	if params.enableAllRemoteLogs {
		gameSettings.RemoteLogSocial = true
		gameSettings.RemoteLogWarnings = true
		gameSettings.RemoteLogErrors = true
		gameSettings.RemoteLogRichPresence = true
		gameSettings.RemoteLogMetrics = true
	}
	if gg, ok := params.guildGroups[params.profile.ActiveGroupID]; ok && len(gg.ActiveFeatures) > 0 {
		gameSettings.ActiveFeatures = gg.ActiveFeatures
	}

	// sessionDurationCeiling caps how long the goroutine below will wait before
	// recording the metric. 72 hours covers multi-day sessions while still
	// bounding the goroutine lifetime for pathological cases.
	const sessionDurationCeiling = 72 * time.Hour

	metricsTags := params.MetricsTags()
	params.sessionDurationOnce.Do(func() {
		go func(metricsTags map[string]string) {
			select {
			case <-session.Context().Done():
			case <-time.After(sessionDurationCeiling):
			}
			// Record the session duration
			p.nk.metrics.CustomGauge("session_duration_seconds", metricsTags, time.Since(timer).Seconds())
		}(metricsTags)
	})

	// Prepare messages to send on login
	messagesToSend := []evr.Message{
		evr.NewLoginSuccess(session.id, request.XPID),
		unrequireMessage,
		gameSettings,
	}
	if err := session.SendEvr(messagesToSend...); err != nil {
		return err
	}

	// Start background ping discovery after login messages are sent.
	// The goroutine is tied to session.Context() and self-terminates on
	// disconnect or completion.
	go p.runPingDiscovery(session)

	return nil
}

// buildLoginSuccessMetricTags assembles the exact tag set emitted with the
// login_success counter. It is the single seam the login path and tests share (so
// tests exercise the real emitted map, not a helper in isolation) and the single
// place SEC-4 bounding is applied across EVERY attacker-controlled field:
//   - SystemInfo strings/ints via addSystemInfoMetricTags (allow-list + buckets)
//   - device_type / build_version via params.MetricsTags() (bounded at that source)
//   - build_number / app_id / publisher_lock via their allow-lists
//   - nevr_version, the nevr-runtime version the client declared (per-player cap, then
//     nevrVersionLabels: a process-wide cap on distinct versions, the rest metricTagOther)
//
// Note: on login_success, headset_type (from addSystemInfoMetricTags) always equals
// device_type (from MetricsTags), and build_number always equals build_version, since
// each pair derives from the same payload field via the same bounding function. This
// duplicate tag-width is intentionally kept: dropping headset_type/build_number from
// the emitted tuple would require also removing them from loginMetricFingerprintFields
// (else boundSystemsPerPlayer's collapse loop re-adds them as metricTagOther), i.e.
// changing the DoS-critical fingerprint/cap logic. Correlated tags do not expand the
// Prometheus series space (device_type/build_version carry identical values), so the
// cost is bytes, not cardinality — not worth touching the fingerprint for.
//
// The fully-bounded tuple then passes through the per-player distinct-system cap
// (boundSystemsPerPlayer), which collapses every FINGERPRINTED attacker-controlled tag
// to metricTagOther once one account exceeds maxDistinctSystemsPerPlayer distinct
// systems. The only attacker-derived tags NOT collapsed are the two low-cardinality
// booleans is_vr/is_pcvr (from MetricsTags, intentionally uncapped at 2 values each and
// deliberately excluded from the fingerprint), so a single client still cannot churn
// Prometheus series by varying any payload field. build_number/app_id/publisher_lock are
// bounded and written BEFORE the cap so they participate in the fingerprint and the
// collapse (loginMetricFingerprintFields).
func buildLoginSuccessMetricTags(params *SessionParameters, limiter *systemFingerprintLimiter) map[string]string {
	tags := params.MetricsTags()
	addSystemInfoMetricTags(tags, params.loginPayload.SystemInfo)
	tags["build_number"] = boundBuildNumberTag(params.loginPayload.BuildNumber)
	tags["app_id"] = boundAppIDTag(params.loginPayload.AppId)
	tags["publisher_lock"] = publisherLockAllowlist.normalize(params.loginPayload.PublisherLock)
	// The fingerprint hashes the normalized version, so the per-player cap sees every distinct one. The
	// process-wide label cap is applied after it, and only to a login the cap let through: an account
	// cycling versions has collapsed to metricTagOther by then and takes no slot from anyone else.
	tags[nevrVersionTag] = normalizeNevrVersion(params.nevrIdentity())
	boundSystemsPerPlayer(limiter, tags, params.UserID())
	if tags[nevrVersionTag] != metricTagOther {
		tags[nevrVersionTag] = nevrVersionLabels.label(params.nevrIdentity())
	}
	return tags
}

// normalizes all the meta headset types to a common format
var headsetMappings = func() map[string]string {

	mappings := map[string][]string{
		"Meta Quest 1":   {"Quest", "Oculus Quest"},
		"Meta Quest 2":   {"Quest 2", "Oculus Quest2"},
		"Meta Quest Pro": {"Quest Pro"},
		"Meta Quest 3":   {"Quest 3", "Oculus Quest3"},
		"Meta Quest 3S":  {"Quest 3S", "Oculus Quest3S"},

		"Meta Quest 1 (Link)":   {"Quest (Link)", "Oculus Quest (Link)"},
		"Meta Quest 2 (Link)":   {"Quest 2 (Link)", "Oculus Quest2 (Link)"},
		"Meta Quest Pro (Link)": {"Quest Pro (Link)", "Oculus Quest Pro (Link)", "Meta Quest Pro (Link)"},
		"Meta Quest 3 (Link)":   {"Quest 3 (Link)", "Oculus Quest3 (Link)"},
		"Meta Quest 3S (Link)":  {"Quest 3S (Link)", "Oculus Quest3S (Link)"},

		"Meta Rift CV1":    {"Oculus Rift CV1"},
		"Meta Rift S":      {"Oculus Rift S"},
		"HTC Vive Elite":   {"Vive Elite"},
		"HTC Vive MV":      {"Vive MV", "Vive. MV"},
		"Bigscreen Beyond": {"Beyond"},
		"Valve Index":      {"Index"},
		"Potato Potato 4K": {"Potato VR"},
	}

	// Create a reverse mapping
	reverse := make(map[string]string)
	for k, v := range mappings {
		for _, s := range v {
			reverse[s] = k
		}
	}

	return reverse
}()

func normalizeHeadsetType(headset string) string {
	if headset == "" {
		return "Unknown"
	}

	if v, ok := headsetMappings[headset]; ok {
		return v
	}

	return headset
}

// formatLoginErrorMessage prefixes err with the player's identity. The game's
// login-failed screen shows only 4 lines, so the prefix must stay on one line
// or NewLocationError's "Select code" line is pushed off-screen.
func formatLoginErrorMessage(xpID evr.EvrId, username, discordID string, err error) string {
	errContent := ""
	if e, ok := status.FromError(err); ok {
		errContent = e.Message()
	} else {
		errContent = err.Error()
	}

	// Format the error message with the XPID prefix
	if username == "" || discordID == "" {
		errContent = fmt.Sprintf("[%s]\n %s", xpID.String(), errContent)
	} else {
		errContent = fmt.Sprintf("%s/%s\n %s", username, xpID.String(), errContent)
	}

	// Replace ": " with ":\n" for better readability
	errContent = strings.Replace(errContent, ": ", ":\n", 2)

	// Word wrap the error message
	errContent = wordwrap.String(errContent, 60)

	return errContent
}

func (p *EvrPipeline) processLoginRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters) error {

	var err error
	if err = p.authenticateSession(ctx, logger, session, params); err != nil {
		return err
	}

	// Refuse a listed Quest version here, before authorizeSession records login history or emits
	// EventUserAuthenticated. The permissions lookup runs only for a login that matches the list.
	if err = blockedQuestVersionRefusal(logger, ServiceSettings(), params.xpID.Token(), session.clientIP, params.profile.ID(), params.BuildNumber(), params.NevrRuntimeVersion(), func() (bool, error) {
		perms, err := ResolveUserPermissions(ctx, p.db, params.profile.ID())
		if err != nil {
			return false, err
		}
		return perms.IsGlobalOperator || perms.IsGlobalDeveloper, nil
	}); err != nil {
		return err
	}

	if params.profile, err = EVRProfileLoad(ctx, p.nk, params.profile.ID()); err != nil {
		return fmt.Errorf("failed to get account: %w", err)
	}

	if err = p.authorizeSession(ctx, logger, session, params); err != nil {
		return err
	}

	if err = p.initializeSession(ctx, logger, session, params); err != nil {
		return err
	}

	return nil
}

// blockedQuestVersionRefusal decides whether blocked_quest_versions refuses a login. It returns the
// BlockedQuestVersionError to send the player, or nil to admit the login.
//
// Only a standalone Quest login (buildversion == StandaloneBuildNumber) whose nevr_identity.version is listed
// is refused, with a leading "v" ignored on both sides. PCVR clients are never refused. exempt runs only for a
// listed login and reports whether the account is a Global Operator or Global Developer. A lookup error refuses
// the login, because the exemption cannot be proven.
//
// The version is declared by the client, so this stops a client that reports the blocked version honestly. It
// is not an access control.
func blockedQuestVersionRefusal(logger *zap.Logger, settings *ServiceSettingsData, xpid, clientIP, uid string, buildNumber evr.BuildNumber, nevrVersion string, exempt func() (bool, error)) error {
	version := strings.TrimPrefix(nevrVersion, "v")
	if version == "" || buildNumber != evr.StandaloneBuildNumber {
		return nil
	}
	listed := slices.ContainsFunc(settings.BlockedQuestVersions, func(v string) bool {
		return strings.TrimPrefix(v, "v") == version
	})
	if !listed {
		return nil
	}

	isExempt, err := exempt()
	if err != nil {
		return fmt.Errorf("failed to resolve user permissions: %w", err)
	}
	if isExempt {
		return nil
	}

	logger.Info("Rejected login: blocked Quest version",
		zap.String("xpid", xpid),
		zap.String("client_ip", clientIP),
		zap.String("uid", uid),
		zap.String("nevr_version", nevrVersion),
	)

	message := settings.BlockedQuestVersionsMessage
	if message == "" {
		message = "This game version is blocked on this server."
	}
	return BlockedQuestVersionError{message: message}
}

// authenticateSession handles the authentication of the login connection.
func (p *EvrPipeline) authenticateSession(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters) (err error) {

	metricsTags := params.MetricsTags()

	// rateLimitDiscordID holds the Discord ID used for rate limiting once the
	// device is resolved to an account. Empty means no rate limit entry is tracked.
	var rateLimitDiscordID string
	authSucceeded := false

	defer func() {
		p.nk.MetricsCounterAdd("session_authenticate", metricsTags, 1)

		// Record a failed attempt so subsequent rapid attempts are throttled.
		// Only record when we have a Discord ID (device was linked to an account)
		// and the authentication did not succeed.
		if rateLimitDiscordID != "" && !authSucceeded {
			p.loginAttemptCache.Add(rateLimitDiscordID, session.clientIP)
		}
	}()

	// Validate the XPID
	if !params.xpID.IsValid() {
		metricsTags["error"] = "invalid_xpid"
		return errors.New("invalid XPID: " + params.xpID.String())
	}

	// Set the basic parameters related to client hardware and software
	if sn := params.loginPayload.HMDSerialNumber; strings.Contains(sn, ":") {
		metricsTags["error"] = "invalid_sn"
		return errors.New("Invalid HMD Serial Number: " + sn)
	}

	if params.loginPayload.BuildNumber != 0 && !slices.Contains(evr.KnownBuilds, params.loginPayload.BuildNumber) {
		logger.Warn("Unknown build version", zap.Int64("build", int64(params.loginPayload.BuildNumber)))
	}

	// Get the user for this device
	params.profile, err = AccountGetDeviceID(ctx, p.db, p.nk, params.xpID.String())
	switch status.Code(err) {
	// The device is not linked to an account.
	case codes.NotFound:

		metricsTags["device_linked"] = "false"

		// the session is authenticated. Automatically link the device.
		if !session.userID.IsNil() {
			if err := p.nk.LinkDevice(ctx, session.UserID().String(), params.xpID.String()); err != nil {
				metricsTags["error"] = "failed_link_device"
				return fmt.Errorf("failed to link device: %w", err)
			}
			params.profile, err = AccountGetDeviceID(ctx, p.db, p.nk, params.xpID.String())
			if err != nil {
				logger.Warn("Failed to get account after linking device", zap.Error(err))
				return fmt.Errorf("failed to get account after linking device: %w", err)
			}

			// The session is not authenticated. Create a link ticket.
		} else {

			if linkTicket, err := p.linkTicket(ctx, params.xpID, session.clientIP, params.loginPayload); err != nil {

				metricsTags["error"] = "link_ticket_error"

				return fmt.Errorf("error creating link ticket: %w", err)
			} else {
				botUsername := "EchoTools"
				if p.appBot != nil && p.appBot.dg != nil {
					if name, _ := botUsernameFromState(p.appBot.dg.State); name != "" {
						botUsername = name
					}
				}

				return DeviceNotLinkedError{
					code:        linkTicket.Code,
					botUsername: botUsername,
				}
			}
		}

	// The device is linked to an account.
	case codes.OK:

		metricsTags["device_linked"] = "true"

		// Capture the Discord ID for rate limiting now that we have a resolved account.
		rateLimitDiscordID = params.profile.DiscordID()

		// Check rate limit before proceeding with authentication.
		if rateLimitDiscordID != "" && !p.loginAttemptCache.Allow(rateLimitDiscordID, session.clientIP) {
			metricsTags["error"] = "rate_limited"
			return status.Error(codes.ResourceExhausted, "too many failed authentication attempts, please try again later")
		}

		var (
			requiresPasswordAuth    = params.profile.HasPasswordSet()
			authenticatedViaSession = !session.userID.IsNil()
			isAccountMismatched     = params.profile.ID() != session.userID.String()
			passwordProvided        = params.authPassword != ""
		)

		if requiresPasswordAuth {

			if !authenticatedViaSession {
				// The session authentication was not successful.
				metricsTags["error"] = "session_auth_failed"
				return errors.New("session authentication failed: account requires password authentication")
			}
		} else {

			if authenticatedViaSession && isAccountMismatched {
				// The device is linked to a different account.
				metricsTags["error"] = "device_link_mismatch"
				logger.Error("Device is linked to a different account.", zap.String("device_user_id", params.profile.ID()), zap.String("session_user_id", session.userID.String()))
				return fmt.Errorf("device linked to a different account. (%s)", params.profile.Username())
			}

			if passwordProvided {
				// This is the first time setting the password.
				if err := LinkEmail(ctx, logger, p.db, uuid.FromStringOrNil(params.profile.ID()), params.profile.ID()+"@"+p.placeholderEmail, params.authPassword); err != nil {
					metricsTags["error"] = "failed_link_email"
					return fmt.Errorf("failed to link email: %w", err)
				}
			}

		}
	}

	// Replace the session context with a derived one that includes the login session ID and the EVR ID
	ctx = session.Context()
	session.Lock()
	if params.profile == nil {
		session.Unlock()
		return errors.New("account is nil")
	}
	session.userID = uuid.FromStringOrNil(params.profile.ID())
	session.SetUsername(params.profile.Username())
	session.logger = session.logger.With(zap.String("loginsid", session.id.String()), zap.String("uid", session.userID.String()), zap.String("evrid", params.xpID.String()), zap.String("username", session.Username()))

	ctx = context.WithValue(ctx, ctxUserIDKey{}, session.userID)     // apiServer compatibility
	ctx = context.WithValue(ctx, ctxUsernameKey{}, session.Username) // apiServer compatibility
	session.ctx = ctx

	session.Unlock()

	// Authentication succeeded — clear any previous failed-attempt count for this Discord ID.
	if rateLimitDiscordID != "" {
		p.loginAttemptCache.Reset(rateLimitDiscordID)
	}
	authSucceeded = true

	return nil
}

func (p *EvrPipeline) authorizeSession(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters) error {

	var err error

	metricsTags := params.MetricsTags()

	p.nk.MetricsCounterAdd("session_authorize", metricsTags, 1)

	// Get the IPQS Data

	// Fails open by contract: IPInfoCache.Get never returns a non-nil error, and
	// a nil params.ipInfo means "unknown", not "clean" (SEC-6). Lookup failures
	// are counted by the ip_info_provider_error / ipqs_* metrics.
	params.ipInfo, _ = p.ipInfoCache.Get(ctx, session.clientIP)

	// The account is now authenticated. Authorize the session.
	if params.profile.IsDisabled() {

		p.nk.MetricsCounterAdd("login_attempt_banned_account", nil, 1)

		logger.Info("Attempted login to banned account.",
			zap.String("xpid", params.xpID.Token()),
			zap.String("client_ip", session.clientIP),
			zap.String("uid", params.profile.ID()),
			zap.Any("login_payload", params.loginPayload))

		metricsTags["error"] = "account_disabled"

		return AccountDisabledError{
			message:   "Account Disabled",
			reportURL: ServiceSettings().ReportURL,
		}
	}

	// Check if the IP is on the deny list.
	if userIDs, err := LoginDeniedClientIPAddressSearch(ctx, p.nk, session.clientIP); err != nil {
		metricsTags["error"] = "failed_ip_denylist_search"
		return fmt.Errorf("failed to search for denied client address: %w", err)
	} else if len(userIDs) > 0 {
		// The IP is on the deny list.
		logger.Info("Attempted login with IP address that is on the deny list.",
			zap.String("xpid", params.xpID.Token()),
			zap.String("client_ip", session.clientIP),
			zap.String("uid", params.profile.ID()),
			zap.Any("denied_ip_owner", userIDs),
			zap.Any("login_payload", params.loginPayload))

		metricsTags["error"] = "ip_deny_list"

		return AccountDisabledError{
			message:   "Account Disabled",
			reportURL: ServiceSettings().ReportURL,
		}
	}

	loginHistory := NewLoginHistory(params.profile.ID())
	if err := StorableRead(ctx, p.nk, params.profile.ID(), loginHistory, true); err != nil {
		return fmt.Errorf("failed to load login history: %w", err)
	}

	// Require IP verification, unless the IP is authorized or the session was authenticated (see newLocationCheckNotRequired).
	if !newLocationCheckNotRequired(logger, session, params, loginHistory.IsAuthorizedIP(session.clientIP)) {

		// IP is not authorized. Add a pending authorization entry.
		//
		// Not batched with anything (#394 task 2): every path out of this block
		// returns, so this is the last storage operation the request performs.
		// The later mutations to loginHistory (Update/UpdateAlternates below) are
		// unreachable from here and are persisted by the EventUserAuthenticated
		// handler, in a different goroutine — not a batching candidate, a
		// different transaction by design.
		entry := loginHistory.AddPendingAuthorizationIP(params.xpID, session.clientIP, params.loginPayload)
		if err := StorableWrite(ctx, p.nk, params.profile.ID(), loginHistory); err != nil {
			return fmt.Errorf("failed to load login history: %w", err)
		}

		// Use the last two digits of the nanos seconds as the 2FA code.
		twoFactorCode := fmt.Sprintf("%02d", entry.CreatedAt.Nanosecond()%100)
		metricsTags["error"] = "ip_verification_required"
		// botUsername is read ONCE here and reused below. The branch at the
		// bottom used to re-read State.User.Username twice more, so a gateway
		// READY landing mid-branch could name a different bot than the one this
		// block already decided to use.
		//
		// The entry condition stays "State.User was present", NOT "the username
		// is non-empty": every path inside this block returns an error, so
		// skipping it lets the login proceed. Gating on a non-empty username
		// would turn a degenerate state (User present, Username "") from a
		// blocked login into an allowed one.
		botUsername, botUserPresent := "", false
		if p.appBot != nil && p.appBot.dg != nil {
			botUsername, botUserPresent = botUsernameFromState(p.appBot.dg.State)
		}
		if botUserPresent {
			if err := p.appBot.SendIPApprovalRequest(ctx, params.profile.ID(), entry, params.ipInfo); err == nil {
				return NewLocationError{
					code:        twoFactorCode,
					botUsername: botUsername,
					useDMs:      true,
				}
			} else {
				if !IsDiscordErrorCode(err, discordgo.ErrCodeCannotSendMessagesToThisUser) {
					metricsTags["error"] = "failed_send_ip_approval_request"
					return fmt.Errorf("failed to send IP approval request: %w", err)
				}
				// The user has DMs from non-friends disabled. Tell them to use the
				// slash command instead.
				//
				// Naming the guild is a nicety; failing to name it is NOT a reason
				// to admit the session. The previous form was an if / else-if /
				// else chain whose FIRST arm could fall through: when the active
				// group resolved to a guild ID but `dg.Guild()` errored -- a stale
				// guild the bot has left, or any transient API failure -- no arm
				// returned, execution left the whole verification block, and
				// authorizeSession went on to authorize a session whose IP had
				// never been verified. That directly contradicted the invariant
				// asserted above ("every path inside this block returns an
				// error").
				//
				// Resolving the name first and then returning unconditionally
				// makes the fall-through unrepresentable rather than merely fixed.
				guildName := ""
				if guildID := p.discordCache.GroupIDToGuildID(params.profile.ActiveGroupID); guildID != "" {
					if guild, err := p.discordCache.dg.Guild(guildID); err == nil {
						guildName = guild.Name
					} else {
						logger.Warn("Could not resolve guild for IP verification message; refusing with the generic form",
							zap.String("guild_id", guildID), zap.Error(err))
					}
				}
				metricsTags["error"] = "ip_verification_failed"
				return ipVerificationLocationError(guildName, botUsername, twoFactorCode)
			}
		}
	}

	params.ignoreSuspensionsOfAltAccounts = loginHistory.IgnoreSuspensionsOfAltAccounts

	// Decide now, from the history as stored: Update below overwrites it. The count is emitted just
	// before SendEvent, after the last rejection, because the history is only saved once the login is
	// accepted and a rejected login that retries would otherwise be counted on every attempt.
	nevrVersionFirstSeen := nevrVersionFirstSeenToday(loginHistory, normalizeNevrVersion(nevrLoginIdentity(params.loginPayload)), time.Now())

	// Ensure the current login entry is in history so alt search includes it.
	loginHistory.Update(params.xpID, session.clientIP, params.loginPayload, params.IsWebsocketAuthenticated)
	if _, err := loginHistory.UpdateAlternates(ctx, p.runtimeLogger, p.nk); err != nil {
		logger.Warn("Failed to discover alternates during login", zap.Error(err))
	}

	firstIDs, _ := loginHistory.AlternateIDs()
	detector := GetCGNATDetector()

	// #516 item 1: refuse the login outright when this machine is the same
	// machine as a currently-disabled account's, instead of admitting the
	// session and kicking it minutes later.
	//
	// Deliberately evaluated before filterStrongAlts narrows firstIDs, so the
	// two filters cannot mask one another; machineMatchedAlts applies its own,
	// stricter test.
	//
	// Off, and it stays off unless the service owner says otherwise -- see
	// RejectDisabledAlternatesOnMachineMatch. ignoreSuspensionsOfAltAccounts is
	// honoured here exactly as the delayed-kick path honours it, so an account
	// cleared by a moderator stays cleared.
	if ServiceSettings().RejectDisabledAlternatesOnMachineMatch && !params.ignoreSuspensionsOfAltAccounts {
		if machineIDs := machineMatchedAlts(loginHistory, firstIDs, detector); len(machineIDs) > 0 {
			disabled, err := disabledAccountIDs(ctx, p.nk, machineIDs)
			if err != nil {
				// Fail open, and say so. This gate is an addition to the
				// existing delayed kick, not a replacement for it: a lookup
				// failure must not lock out a legitimate player, and the
				// delayed path still runs behind it.
				logger.Warn("Failed to check machine-matched alternates for disabled accounts", zap.Error(err))
			} else if len(disabled) > 0 {
				p.nk.MetricsCounterAdd("login_rejected_machine_matched_disabled_alt", nil, 1)

				logger.Info("Rejected login: machine fingerprint matches a disabled account.",
					zap.String("xpid", params.xpID.Token()),
					zap.String("client_ip", session.clientIP),
					zap.String("uid", params.profile.ID()),
					zap.Strings("disabled_alt_uids", disabled))

				metricsTags["error"] = "machine_matched_disabled_alt"

				// The same error a disabled account itself gets. The detail is
				// in the server log above -- note that this is a zap entry in
				// nakama.log, NOT an AuditLogSend to a guild's Discord audit
				// channel, so a moderator investigating a rejection will not
				// find it there.
				return AccountDisabledError{
					message:   "Account Disabled",
					reportURL: ServiceSettings().ReportURL,
				}
			}
		}
	}

	if detector != nil {
		firstIDs = filterStrongAlts(loginHistory, firstIDs, detector)
	}
	params.enforcementUserIDs = append(firstIDs, params.profile.ID())
	journals, err := EnforcementJournalsLoad(ctx, p.nk, params.enforcementUserIDs)
	if err != nil {
		return fmt.Errorf("failed to load enforcement journals: %w", err)
	}
	inheritanceMap := p.guildGroupRegistry.InheritanceByParentGroupID()
	if params.gameModeSuspensionsByGroupID, err = CheckEnforcementSuspensions(journals, inheritanceMap, p.guildGroupRegistry.InheritanceFilters()); err != nil {
		metricsTags["error"] = "failed_check_suspensions"
		return fmt.Errorf("failed to check suspensions: %w", err)
	}

	metricsTags["error"] = "nil"

	if nevrVersionFirstSeen {
		emitNevrVersionFirstSeen(logger, p.nk.metrics, nevrVersionLabels, params.profile.ID(), params.loginPayload, time.Now())
	}

	SendEvent(ctx, p.nk, &EventUserAuthenticated{
		UserID:                   params.profile.ID(),
		XPID:                     params.xpID,
		ClientIP:                 session.clientIP,
		LoginPayload:             params.loginPayload,
		IsWebSocketAuthenticated: params.IsWebsocketAuthenticated,
	})

	return nil
}

// loginProfileReapply holds the mutations login must re-assert when its profile
// write loses a version race and has to be retried against a freshly read
// profile.
//
// Every field is a RULE, not a captured value to replay: apply re-evaluates each
// one against the profile it is handed. That distinction is the whole point — the
// retry exists so a concurrent writer's committed work survives, and replaying
// this session's pre-conflict snapshot would discard exactly that work.
type loginProfileReapply struct {
	// setActiveGroupID is true only when this session deliberately chose a new
	// active group. When false the fresh profile's active group is left alone,
	// since it may be a change the concurrent writer just made on purpose.
	setActiveGroupID bool
	activeGroupID    uuid.UUID

	// fixBrokenCosmetics mirrors !profile.IgnoreBrokenCosmetics.
	fixBrokenCosmetics bool

	// username, plus the guilds whose UsernameOnly role forces the player's
	// display name to it.
	username             string
	usernameOnlyGroupIDs []string

	// displayNamesOwnedByOthers lists the in-game names this login found
	// registered to a different account. Any matching name on the fresh profile is
	// pruned again, so a retry cannot resurrect a name the server had already
	// rejected for this player.
	//
	// Matched with strings.EqualFold, exactly as the prune in initializeSession
	// does. Case folding is NOT the same as lowercasing both sides — EqualFold
	// applies simple Unicode folding, so pairs like 'ſ'/'s' compare equal to it and
	// not to strings.ToLower. Keeping the same comparison here is what makes this a
	// re-evaluation of the original rule rather than a slightly different one.
	displayNamesOwnedByOthers []string

	// overrideBaselines maps a guild group to the Discord nickname this login
	// recorded as that group's override baseline. It is re-applied on retry with the
	// other login mutations, so a version conflict does not drop the baseline.
	overrideBaselines map[string]string
}

// apply re-applies the login mutations to profile. It is safe to call repeatedly
// and is deliberately NOT a wholesale write of this session's in-game name map:
// the guild-rename RPC writes that same map, so overwriting it would clobber a
// rename that landed while we were writing.
func (r loginProfileReapply) apply(profile *EVRProfile) error {
	if r.setActiveGroupID {
		profile.SetActiveGroupID(r.activeGroupID)
	}
	if r.fixBrokenCosmetics {
		profile.FixBrokenCosmetics()
	}
	for _, groupID := range r.usernameOnlyGroupIDs {
		profile.SetGroupDisplayName(groupID, r.username)
	}
	for groupID, nick := range r.overrideBaselines {
		profile.SetGroupIGNData(groupID, profile.GetGroupIGNData(groupID).WithOverrideNick(nick))
	}
	for gID, gn := range profile.DisplayNamesByGroupID() {
		for _, taken := range r.displayNamesOwnedByOthers {
			if strings.EqualFold(gn, taken) {
				profile.DeleteGroupDisplayName(gID)
				break
			}
		}
	}
	return nil
}

// shouldRefreshIGNFromDiscord reports whether the login-time per-guild resync in
// initializeSession may replace this group's stored in-game name with the
// player's Discord nickname for that guild.
//
// Two independent rules combine here. IsProtectedFromDiscordSync is the
// "may Discord touch this name at all" rule and is shared with syncMembersIGN.
// The isActiveGroup/empty-name test is the login site's own scope rule: only the
// group the player is currently playing under is resynced every login, plus any
// group that has no name yet and therefore has nothing to lose.
//
// This is extracted from the loop body so the decision can be tested directly;
// initializeSession itself needs a live session, pipeline, storage and Discord
// client, and is not reachable from a unit test.
func shouldRefreshIGNFromDiscord(ign GroupInGameName, isActiveGroup bool, memberNick string) bool {
	if ign.IsProtectedFromDiscordSync(memberNick) {
		return false
	}
	return isActiveGroup || sanitizeDisplayName(ign.DisplayName) == ""
}

// ignFromDiscord returns ign carrying the Discord-derived name memberNick. It is
// the rescue the login-time resync applies once shouldRefreshIGNFromDiscord has
// allowed it, extracted so it can be tested directly for the same reason.
// IsOverride is cleared because the name now came from Discord, as
// syncMembersIGN does through SetGroupDisplayName.
func ignFromDiscord(ign GroupInGameName, memberNick string) GroupInGameName {
	ign.DisplayName = memberNick
	ign.IsOverride = false
	ign.OverrideNick = ""
	return ign
}

// ignFromDisplayNameHistory returns ign defaulted to the latest name the display
// name history holds for groupID, when ign has no name that renders. It is the login loop's
// fallback ahead of the Discord refresh, extracted so it can be tested directly.
func ignFromDisplayNameHistory(ign GroupInGameName, groupID string, history *DisplayNameHistory) GroupInGameName {
	if sanitizeDisplayName(ign.DisplayName) == "" {
		// Use the latest in-game name from the display name history.
		if dn, _ := history.LatestGroup(groupID); dn != "" {
			// If the display name history has a name for this group, default to it.
			ign.GroupID = groupID
			ign.DisplayName = sanitizeDisplayName(dn)
			ign.IsOverride = false
			ign.OverrideNick = ""
		}
	}
	return ign
}

func (p *EvrPipeline) initializeSession(ctx context.Context, logger *zap.Logger, session *sessionWS, params *SessionParameters) error {
	var err error
	serviceSettings := ServiceSettings()
	// Enable session debugging if the account metadata or global settings have Debug set.
	params.enableAllRemoteLogs = params.enableAllRemoteLogs || params.profile.EnableAllRemoteLogs || serviceSettings.EnableSessionDebug

	metricsTags := params.MetricsTags()
	defer func() {
		p.nk.MetricsCounterAdd("session_initialize", metricsTags, 1)
	}()

	metadataUpdated := false

	params.guildGroups, err = GuildUserGroupsList(ctx, p.nk, p.guildGroupRegistry, params.profile.ID())
	if err != nil {
		metricsTags["error"] = "failed_get_groups"
		return fmt.Errorf("failed to get groups: %w", err)
	}

	if len(params.guildGroups) == 0 {
		// A user in no guild at all (a new /device account outside every
		// EchoVRCE-enabled Discord server) lands in the default guild group
		// rather than being refused (#749).
		params.guildGroups, err = ensureDefaultGuildMembership(ctx, logger, p.nk, p.guildGroupRegistry, params.profile.ID(), params.guildGroups)
		if err != nil {
			logger.Warn("Could not add user to the default guild group", zap.String("uid", params.profile.ID()), zap.Error(err))
		}
	}

	if serviceSettings.SyncGuildMembersWithoutIntent() {
		params.guildGroups, err = syncGuildMembersAndReloadGroups(ctx, logger, params.profile.DiscordID(), params.guildGroups, true, p.discordCache.syncMember, func() (map[string]*GuildGroup, error) {
			return GuildUserGroupsList(ctx, p.nk, p.guildGroupRegistry, params.profile.ID())
		})
		if err != nil {
			return fmt.Errorf("failed to reload guild groups after role sync: %w", err)
		}
	}

	if len(params.guildGroups) == 0 {
		// User is not in any groups, and the default group could not be joined.
		metricsTags["error"] = "user_not_in_any_groups"
		// A profile with no active group resolves to no guild; syncing an
		// unresolvable guild only produces "guild group not found".
		if guildID := p.discordCache.GroupIDToGuildID(params.profile.ActiveGroupID); isSyncableGuildID(guildID) {
			p.discordCache.QueueSyncMember(guildID, params.profile.DiscordID(), true)
		}

		return fmt.Errorf("user is not in any groups, try again in 30 seconds")
	}

	// If the active group is missing from guildGroups (registry race, state
	// load failure, etc.), fall back to the largest guild for this session.
	// For new players (uuid.Nil), persist the assignment so they get a real group.
	// For existing players with a real group that's temporarily unresolvable,
	// use session-only fallback — don't overwrite their stored choice.
	storedActiveGroupID := params.profile.GetActiveGroupID()
	groupIDAutoAssigned := false
	// activeGroupIDPersist records whether THIS session deliberately changed the
	// stored active group. Only then may a storage retry re-assert it against a
	// freshly read profile; otherwise the retry would revert an active-group
	// change committed by the very writer we are retrying around.
	activeGroupIDPersist := false
	if _, ok := params.guildGroups[params.profile.ActiveGroupID]; !ok {

		groupIDs := make([]string, 0, len(params.guildGroups))
		for id := range params.guildGroups {
			groupIDs = append(groupIDs, id)
		}

		// Sort the groups by the edgecount (largest first)
		slices.SortStableFunc(groupIDs, func(a, b string) int {
			return int(params.guildGroups[a].Group.EdgeCount - params.guildGroups[b].Group.EdgeCount)
		})
		slices.Reverse(groupIDs)

		fallbackID := uuid.FromStringOrNil(groupIDs[0])
		logger.Warn("Active group not in guild registry, using session fallback",
			zap.String("uid", params.profile.UserID()),
			zap.String("stored_gid", storedActiveGroupID.String()),
			zap.String("fallback_gid", fallbackID.String()))
		params.profile.SetActiveGroupID(fallbackID)

		if storedActiveGroupID == uuid.Nil {
			// New player with no group set — persist the assignment
			metadataUpdated = true
			activeGroupIDPersist = true
		} else {
			// Existing player whose group is temporarily unresolvable — session only
			groupIDAutoAssigned = true
		}
	}

	// Resolve all system group memberships in a single query
	userPerms, err := ResolveUserPermissions(ctx, p.db, session.userID.String())
	if err != nil {
		metricsTags["error"] = "group_check_failed"
		return fmt.Errorf("failed to resolve user permissions: %w", err)
	}

	// Set flags based on cached permissions
	if userPerms.IsGlobalDeveloper {
		params.isGlobalDeveloper = true
		params.isGlobalOperator = true
	} else if userPerms.IsGlobalOperator {
		params.isGlobalOperator = true
	}

	// Cache permissions in context for downstream use
	ctx = WithUserPermissions(ctx, userPerms)

	// Update in-memory account metadata for guilds that the user has
	// the force username role.
	//
	// usernameOnlyGroupIDs records which guilds this enforcement applies to so a
	// storage retry further down can re-assert it against a freshly read profile
	// (see the reapply closure below). Without that, a retry would drop the
	// session back to whatever display name storage happens to hold, silently
	// bypassing the guild's UsernameOnly role for the rest of the session.
	usernameOnlyGroupIDs := make([]string, 0, len(params.guildGroups))
	for groupID, gg := range params.guildGroups {
		if gg.HasRole(session.userID.String(), gg.RoleMap.UsernameOnly) {
			usernameOnlyGroupIDs = append(usernameOnlyGroupIDs, groupID)
			params.profile.SetGroupDisplayName(groupID, params.profile.Username())
		}
	}

	latencyHistory := &LatencyHistory{}
	if err := StorableRead(ctx, p.nk, session.userID.String(), latencyHistory, true); err != nil {
		metricsTags["error"] = "failed_load_latency_history"
		return fmt.Errorf("failed to load latency history: %w", err)
	}
	params.latencyHistory.Store(latencyHistory)

	// Load per-player unreachable server records.
	unreachable, err := LoadUnreachableServers(ctx, p.nk, session.userID.String())
	if err != nil {
		logger.Warn("Failed to load unreachable servers, starting fresh", zap.Error(err))
		unreachable = NewUnreachableServers()
	}
	params.unreachableServers.Store(unreachable)

	// Load the display name history for the player.
	displayNameHistory, err := DisplayNameHistoryLoad(ctx, p.nk, session.userID.String())
	if err != nil {
		logger.Warn("Failed to load display name history", zap.Error(err))
		return fmt.Errorf("failed to load display name history: %w", err)
	}

	// Get/Set the current IGN for each guild group.
	overrideBaselines := make(map[string]string)
	for groupID, gg := range params.guildGroups {
		// Default to the username, or whatever was last used.
		groupIGN := params.profile.GetGroupIGNData(groupID)

		if params.userDisplayNameOverride != "" && !groupIGN.IsLocked {
			// If the user has provided a display name override and the IGN is not locked, use that.
			groupIGN.DisplayName = params.userDisplayNameOverride
			groupIGN.IsOverride = true
		}

		groupIGN = ignFromDisplayNameHistory(groupIGN, groupID, displayNameHistory)

		// An unlocked override's release and its baseline both depend on the player's
		// Discord nickname, so it is read when a decision needs it. The refresh below
		// reuses the same read.
		isActiveGroup := groupID == params.profile.ActiveGroupID
		var member *discordgo.Member
		memberNick := ""
		if isActiveGroup || sanitizeDisplayName(groupIGN.DisplayName) == "" || (groupIGN.IsOverride && !groupIGN.IsLocked) {
			m, err := p.discordCache.GuildMember(gg.GuildID, params.profile.DiscordID())
			if err != nil {
				if !IsDiscordErrorCode(err, discordgo.ErrCodeUnknownMember) {
					logger.Warn("Failed to get guild member", zap.String("guild_id", gg.GuildID), zap.String("discord_id", params.profile.DiscordID()), zap.Error(err))
				}
			} else {
				member = m
				memberNick = InGameName(member)
			}
		}

		// An unlocked override with no baseline records the nickname now, so the
		// player's next nickname change releases it. The write goes out with the
		// login's other mutations (metadataUpdated).
		if next := groupIGN.WithOverrideNick(memberNick); next.OverrideNick != groupIGN.OverrideNick {
			groupIGN = next
			overrideBaselines[groupID] = memberNick
			metadataUpdated = true
		}

		if member != nil && shouldRefreshIGNFromDiscord(groupIGN, isActiveGroup, memberNick) {
			if memberNick != "" {
				// If the member is found, use it as their in-game name.
				groupIGN = ignFromDiscord(groupIGN, memberNick)
			} else {
				// If the group in-game name is empty, remove it; the active group ID will be used.
				params.profile.DeleteGroupDisplayName(groupID)
			}
		}
		// Use the in-game name from the guild member.
		params.profile.SetGroupIGNData(groupID, groupIGN)
	}

	// Check if any of the player's current in-game names are owned by someone else.
	displayNames := make([]string, 0)
	for _, dn := range params.profile.DisplayNamesByGroupID() {
		displayNames = append(displayNames, dn)
	}

	// displayNamesOwnedByOthers collects every in-game name this login found to
	// belong to a different account. It is re-evaluated against the fresh profile
	// on a storage retry (see the reapply closure below) so the prune below cannot
	// be undone by adopting a reloaded profile. Names are stored verbatim; the
	// retry matches them with strings.EqualFold, the same comparison the prune
	// below uses.
	displayNamesOwnedByOthers := make([]string, 0)

	// The notification goroutine below must not close over params.profile: the
	// retry path further down reassigns that field, which would be a data race
	// against these reads. Snapshot the two values it needs up front.
	notifyDiscordID := params.profile.DiscordID()
	notifyUsername := params.profile.Username()

	if ownerMap, err := DisplayNameOwnerSearch(ctx, p.nk, displayNames); err != nil {
		logger.Warn("Failed to check display name owner", zap.Any("display_names", displayNames), zap.Error(err))
	} else {
		// Prune the in-game names that are owned by someone else.
		var notices []displayNameNotice
		displayNamesOwnedByOthers, notices = pruneDisplayNamesOwnedByOthers(params.profile, displayNameHistory, ownerMap, serviceSettings.DisplayNameInUseNotifications, time.Now())
		if len(notices) > 0 {
			player := displayNameNoticePlayer{UserID: params.profile.ID(), DiscordID: notifyDiscordID, Username: notifyUsername}
			go sendDisplayNameNotices(ctx, logger, p.discordCache.displayNameNoticeDeps(), player, notices)
		}
	}

	// Update the in-game names for the player (in the display name history).
	igns := make([]string, 0, len(params.profile.DisplayNamesByGroupID()))
	for groupID := range params.profile.DisplayNamesByGroupID() {
		igns = append(igns, params.profile.GetGroupIGN(groupID))
	}
	displayNameHistory.ReplaceInGameNames(igns)

	// Update the display name history for the active group, marking this name as an in-game-name.
	// Use the current display name from the profile instead of querying the potentially stale history
	activeGroupDisplayName, found := params.profile.GetGroupDisplayName(params.profile.ActiveGroupID)
	if !found || activeGroupDisplayName == "" {
		// Fallback to username if no display name is set
		activeGroupDisplayName = params.profile.Username()
	}
	displayNameHistory.Update(params.profile.ActiveGroupID, activeGroupDisplayName, params.profile.Username(), true)

	if err := DisplayNameHistoryStore(ctx, p.nk, session.userID.String(), displayNameHistory); err != nil {
		logger.Warn("Failed to store display name history", zap.Error(err))
	}

	if settings, err := LoadMatchmakingSettings(ctx, p.nk, session.userID.String()); err != nil {
		logger.Warn("Failed to load matchmaking settings", zap.Error(err))
		return fmt.Errorf("failed to load matchmaking settings: %w", err)
	} else {
		updated := false

		// Check if user is a moderator (enforcer or operator) with green division
		hasGreenInDivisions := slices.Contains(settings.Divisions, "green")
		hasGreenInExcluded := slices.Contains(settings.ExcludedDivisions, "green")

		// Determine if user is a moderator - use cached permissions
		isModerator := userPerms.IsGlobalOperator
		if !isModerator && params.profile.ActiveGroupID != "" {
			// Check if user is an enforcer in their active guild
			if gg, ok := params.guildGroups[params.profile.ActiveGroupID]; ok {
				isModerator = gg.IsEnforcer(session.userID.String())
			}
		}

		// Moderators with green in their divisions are protected from automatic removal
		isProtectedModerator := isModerator && hasGreenInDivisions

		// If the player account is less than 7 days old, then assign the "green" division to the player.
		if params.profile.account != nil && params.profile.account.User != nil && params.profile.account.User.CreateTime != nil && time.Since(params.profile.account.User.CreateTime.AsTime()) < time.Duration(serviceSettings.Matchmaking.GreenDivisionMaxAccountAgeDays)*24*time.Hour {
			if !hasGreenInDivisions {
				settings.Divisions = append(settings.Divisions, "green")
				updated = true
			}
			if hasGreenInExcluded {
				updated = true
				// Remove the "green" division from the excluded divisions.
				settings.ExcludedDivisions, _ = RemoveFromStringSlice(settings.ExcludedDivisions, "green")
			}

		} else {
			// Old accounts lose green UNLESS they're protected moderators
			if hasGreenInDivisions && !isProtectedModerator {
				// Remove the "green" division from the divisions.
				updated = true
				settings.Divisions, _ = RemoveFromStringSlice(settings.Divisions, "green")
			}
			// Only add to excluded if:
			// - Not already in excluded
			// - Not a moderator (moderators manage their own divisions)
			// - Green is not in divisions (was removed or never had it)
			// Check after potential removal
			if !hasGreenInExcluded && !isModerator && !slices.Contains(settings.Divisions, "green") {
				updated = true
				// Add the "green" division to the excluded divisions.
				settings.ExcludedDivisions = append(settings.ExcludedDivisions, "green")

			}
		}

		if updated {
			if err := StoreMatchmakingSettings(ctx, p.nk, session.userID.String(), settings); err != nil {
				logger.Warn("Failed to save matchmaking settings", zap.Error(err))
				return fmt.Errorf("failed to save matchmaking settings: %w", err)
			}
		}

		params.matchmakingSettings = &settings
	}

	if !params.profile.IgnoreBrokenCosmetics {
		if u := params.profile.FixBrokenCosmetics(); u {
			metadataUpdated = true
		}
	}
	eqconfig := NewEarlyQuitPlayerState()
	if err := StorableRead(ctx, p.nk, params.profile.ID(), eqconfig, true); err != nil {
		logger.Warn("Failed to load early quitter config", zap.Error(err))
	} else {
		params.earlyQuitConfig.Store(eqconfig)
	}

	if metadataUpdated {
		// If the guild was auto-assigned as a temporary fallback, restore
		// the original stored value before persisting so the player's
		// explicit choice is preserved. Re-apply the fallback afterward
		// so the current session still functions.
		var sessionFallbackGID uuid.UUID
		if groupIDAutoAssigned {
			sessionFallbackGID = params.profile.GetActiveGroupID()
			params.profile.SetActiveGroupID(storedActiveGroupID)
		}

		userID := params.profile.ID()

		// The mutations that set metadataUpdated are re-applied here to a freshly
		// read profile on a retry: the resolved active group, and the
		// broken-cosmetic repair.
		//
		// The competing writers are the Discord member-sync path and the
		// guild-rename RPC, both of which write this same key and are driven by
		// Discord commands, account linking, and this player's other reconnect
		// attempts — none of which are sequenced against this session. A version
		// conflict is therefore realistic and must not reject the login outright.
		//
		// Not the QueueSyncMember call earlier in this function: that one sits on
		// the "user is not in any groups" branch and returns immediately after, so
		// it never reaches this write.
		//
		// reapply runs ONLY on a retry, and only against a profile just read from
		// storage. Everything it does is therefore expressed as a rule re-evaluated
		// against that fresh profile, never as a replay of this session's stale
		// values — replaying stale values is exactly how the concurrent writer's
		// work gets discarded.
		//
		// The in-game names recomputed earlier in this function are deliberately
		// NOT re-applied wholesale: the guild-rename RPC writes that same map, and
		// overwriting it would clobber a rename that landed while we were writing.
		// On a retry the fresh profile's IGNs win; login recomputes them on the next
		// connect anyway. The two IGN rules that are *enforcement* rather than
		// preference are re-evaluated, because dropping them would leave the session
		// running with a name the server had already rejected:
		//   - guilds with the UsernameOnly role must show the username;
		//   - a name found to belong to another account must not be used.
		reapply := loginProfileReapply{
			setActiveGroupID:          activeGroupIDPersist,
			activeGroupID:             params.profile.GetActiveGroupID(),
			fixBrokenCosmetics:        !params.profile.IgnoreBrokenCosmetics,
			username:                  params.profile.Username(),
			usernameOnlyGroupIDs:      usernameOnlyGroupIDs,
			displayNamesOwnedByOthers: displayNamesOwnedByOthers,
			overrideBaselines:         overrideBaselines,
		}

		// Use EVRProfileUpdate to persist changes AND invalidate the ServerProfile cache
		//
		// Already one transaction, and the only one this function performs (#394
		// task 2): EVRProfileUpdate commits the account metadata update, the
		// profile storage write and the ServerProfile cache delete in a single
		// nk.MultiUpdate (evr_account.go). There is no second write in
		// initializeSession to batch it with.
		updated, err := evrProfileUpdateWithRetry(ctx, p.nk, userID, params.profile, reapply.apply)
		if err != nil {
			metricsTags["error"] = "failed_update_profile"
			// Restore the session fallback before bailing so params.profile is
			// never left holding the stored value it was temporarily swapped to.
			if groupIDAutoAssigned {
				params.profile.SetActiveGroupID(sessionFallbackGID)
			}
			return fmt.Errorf("failed to update user profile: %w", err)
		}
		params.profile = updated

		if groupIDAutoAssigned {
			params.profile.SetActiveGroupID(sessionFallbackGID)
		}
	}

	s := session
	// Register initial status tracking and presence(s) for this session.
	s.statusRegistry.Follow(s.id, map[uuid.UUID]struct{}{s.userID: {}})

	// Both notification and status presence.
	s.tracker.TrackMulti(ctx, s.id, []*TrackerOp{
		// EVR packet data stream for the login session by user ID, and service ID, with EVR ID
		{
			Stream: PresenceStream{Mode: StreamModeService, Subject: s.userID, Label: StreamLabelLoginService},
			Meta:   PresenceMeta{Format: s.format, Username: session.Username(), Hidden: false},
		},
		// EVR packet data stream for the login session by session ID and service ID, with EVR ID
		{
			Stream: PresenceStream{Mode: StreamModeService, Subject: s.id, Label: StreamLabelLoginService},
			Meta:   PresenceMeta{Format: s.format, Username: session.Username(), Hidden: false},
		},
		// Notification presence.
		{
			Stream: PresenceStream{Mode: StreamModeNotifications, Subject: s.userID},
			Meta:   PresenceMeta{Format: s.format, Username: s.Username(), Hidden: false},
		},

		// Status presence.
		{
			Stream: PresenceStream{Mode: StreamModeStatus, Subject: s.userID},
			Meta:   PresenceMeta{Format: s.format, Username: s.Username(), Status: ""},
		},
	}, s.userID)

	// Their friends are told they are online; Close tells them when this session is what ends it.
	s.statusTracked.Store(true)
	p.friendPresenceOnline(ctx, s.logger, s.userID)

	return nil
}

func (p *EvrPipeline) channelInfoRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	if _, ok := in.(*evr.ChannelInfoRequest); !ok {
		return fmt.Errorf("expected *evr.ChannelInfoRequest, got %T", in)
	}

	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}

	if params.profile == nil {
		return errors.New("player profile not loaded")
	}

	groupID := params.profile.GetActiveGroupID()

	if groupID.IsNil() {
		return fmt.Errorf("active group is nil")
	}

	key := fmt.Sprintf("channelInfo,%s", groupID.String())

	// Check the cache first
	if message := p.MessageCacheLoad(key); message != nil {
		return session.SendEvrUnrequire(message)
	}

	g, ok := params.guildGroups[groupID.String()]
	if !ok {
		return fmt.Errorf("guild group not found: %s", groupID.String())
	}

	resource := evr.NewChannelInfoResource()

	resource.Groups = make([]evr.ChannelGroup, 4)
	for i := range resource.Groups {
		resource.Groups[i] = evr.ChannelGroup{
			ChannelUuid:  strings.ToUpper(g.ID().String()),
			Name:         g.Name(),
			Description:  g.Description(),
			Rules:        guildRulesLine(g.Description(), g.State.RulesText),
			RulesVersion: 1,
			Link:         fmt.Sprintf("https://discord.gg/channel/%s", g.GuildID),
			Priority:     uint64(i),
			RAD:          true,
		}
	}

	message := evr.NewSNSChannelInfoResponse(resource)
	p.MessageCacheStore(key, message, time.Minute*3)

	// send the document to the client
	return session.SendEvrUnrequire(message)
}

func (p *EvrPipeline) loggedInUserProfileRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) (err error) {
	request, ok := in.(*evr.LoggedInUserProfileRequest)
	if !ok {
		return fmt.Errorf("expected *evr.LoggedInUserProfileRequest, got %T", in)
	}
	// Start a timer to add to the metrics
	timer := time.Now()
	defer func() { p.nk.metrics.CustomTimer("loggedInUserProfileRequest", nil, time.Since(timer)) }()

	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}
	userID := session.userID.String()
	groupID := params.profile.GetActiveGroupID().String()

	modes := []evr.Symbol{
		evr.ModeArenaPublic,
		evr.ModeCombatPublic,
	}

	serverProfile, err := UserServerProfileFromParameters(ctx, logger, p.db, p.nk, params, groupID, modes, 0)
	if err != nil {
		return fmt.Errorf("failed to get server profile: %w", err)
	}

	// Store the server profile for later retrieval by other players
	if err := ServerProfileStore(ctx, p.nk, userID, serverProfile); err != nil {
		logger.Warn("Failed to store server profile", zap.Error(err))
	}

	clientProfile := NewClientProfile(ctx, params.profile, serverProfile)

	if params.earlyQuitConfig != nil {
		if cfg := params.earlyQuitConfig.Load(); cfg != nil {
			// Populate all 6 binary profile fields. penaltyts is the stamp; the lockout expiry follows in the
			// update sent after the profile, because the client's login path passes no expiry.
			clientProfile.EarlyQuitFeatures = loginEarlyQuitFeatures(userID, cfg, time.Now())
			// The client reads its early quit state from the server profile (evr.ServerProfile
			// EarlyQuitFeatures); this copy is the one sent at login, after the stored one was written.
			eq := clientProfile.EarlyQuitFeatures
			serverProfile.EarlyQuitFeatures = &eq
		}
	}

	// Check if the user is required to go through community values
	journal := NewGuildEnforcementJournal(userID)
	if err := StorableRead(ctx, p.nk, userID, journal, true); err != nil {
		logger.Warn("Failed to search for community values", zap.Error(err))
	} else if journal.CommunityValuesCompletedAt.IsZero() {
		clientProfile.Social.CommunityValuesVersion = 0
	}

	// Send the profile response
	if err := session.SendEvr(evr.NewLoggedInUserProfileSuccess(request.EvrID, clientProfile, serverProfile)); err != nil {
		return err
	}

	// Send early quit config and feature flags on login (unless penalty system is disabled or silent mode is enabled)
	ss := ServiceSettings()
	if p.earlyQuitMessageTrigger != nil && ss != nil && ss.Matchmaking.EnableEarlyQuitPenalty && !ss.Matchmaking.SilentEarlyQuitSystem {
		state := NewEarlyQuitPlayerState()
		if params.earlyQuitConfig != nil {
			if cfg := params.earlyQuitConfig.Load(); cfg != nil {
				state = cfg
			}
		}
		if err := p.earlyQuitMessageTrigger.SendEarlyQuitOnLogin(ctx, session, state); err != nil {
			logger.Warn("Failed to send early quit messages on login", zap.Error(err))
		}
	}

	return nil
}

func (p *EvrPipeline) updateClientProfileRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.UpdateClientProfile)
	if !ok {
		return fmt.Errorf("expected *evr.UpdateClientProfile, got %T", in)
	}

	if err := p.handleClientProfileUpdate(ctx, logger, session, request.XPID, request.Payload); err != nil {
		// This failure was never logged: the client got UpdateProfileFailure (and
		// then UpdateProfileSuccess below), and the server kept no record that
		// the update, a cleared new_unlocks included, was dropped.
		clearVersion := uint64(0)
		if c := request.Payload.Customization; c != nil {
			clearVersion = c.ClearNewUnlocksVersion
		}
		logger.Warn("Client profile update was not persisted",
			zap.Error(err),
			zap.Bool("version_conflict", isVersionConflictError(err)),
			zap.Int("new_unlocks", len(request.Payload.NewUnlocks)),
			zap.Uint64("clear_new_unlocks_version", clearVersion),
		)
		if err := session.SendEvr(evr.NewUpdateProfileFailure(request.XPID, uint64(400), err.Error())); err != nil {
			logger.Error("Failed to send UpdateProfileFailure", zap.Error(err))
		}
	}

	return session.SendEvrUnrequire(evr.NewUpdateProfileSuccess(&request.XPID))
}

func (p *EvrPipeline) handleClientProfileUpdate(ctx context.Context, logger *zap.Logger, session *sessionWS, evrID evr.EvrId, update evr.ClientProfile) error {
	// Set the EVR ID from the context
	update.EvrID = evrID

	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}
	userID := session.userID.String()
	groupID := params.profile.GetActiveGroupID().String()
	gg := p.guildGroupRegistry.Get(groupID)
	if gg == nil {
		return fmt.Errorf("guild group not found: %s", groupID)
	}

	hasCompleted := update.Social.CommunityValuesVersion != 0

	if hasCompleted {

		// Check if the user is required to go through community values
		journal := NewGuildEnforcementJournal(userID)
		if err := StorableRead(ctx, p.nk, userID, journal, true); err != nil {
			logger.Warn("Failed to search for community values", zap.Error(err))
		} else if journal.CommunityValuesCompletedAt.IsZero() {

			journal.CommunityValuesCompletedAt = time.Now().UTC()

			// DELIBERATELY NOT batched with the EVRProfileUpdate at the end of
			// this function (#394 task 2), even though nothing reads between
			// them: this write and that one have different failure contracts. A
			// failure here is a warning and the client's profile update still
			// proceeds; a failure there rejects the request. Folding them into
			// one transaction would make a version conflict on the enforcement
			// journal — which is contended enough to have its own retry variant,
			// SyncJournalAndProfileWithRetry — reject the player's profile
			// update outright. That is a strictly worse outcome than the
			// unrecorded community-values timestamp this warning accepts.
			//
			// Each write is already atomic in itself: SyncJournalAndProfile
			// commits the journal and its suspension-profile projection in one
			// nk.MultiUpdate via StorableWriteMany.
			if err := SyncJournalAndProfile(ctx, p.nk, userID, journal); err != nil {
				logger.Warn("Failed to write community values", zap.Error(err))
			}

			// Log the audit message
			if _, err := p.appBot.LogAuditMessage(ctx, groupID, fmt.Sprintf("User <@%s> (%s) has accepted the community values.", params.DiscordID(), EscapeDiscordMarkdown(params.profile.Username())), false); err != nil {
				logger.Warn("Failed to log audit message", zap.Error(err))
			}
		}

	}

	profile, err := EVRProfileLoad(ctx, p.nk, userID)
	if err != nil {
		return fmt.Errorf("failed to load account profile: %w", err)
	}

	// Determine if this user is an enforcer (global operator or guild enforcer).
	isEnforcer := params.isGlobalOperator
	if !isEnforcer {
		if gg, ok := params.guildGroups[groupID]; ok {
			isEnforcer = gg.IsEnforcer(userID)
		}
	}

	if isEnforcer {
		ghostTriggered := p.trackSpamActions(ctx, logger, params, groupID, userID, SpamActionGhost,
			profile.GhostedPlayers, update.GhostedPlayers.Players)
		muteTriggered := p.trackSpamActions(ctx, logger, params, groupID, userID, SpamActionMute,
			profile.MutedPlayers, update.MutedPlayers.Players)

		// Remove targets that triggered spam actions from the enforcer's lists.
		// This prevents the enforcer from permanently ghosting/muting the target
		// after the enforcement action has been taken.
		update.GhostedPlayers.Players = removeTriggeredPlayers(update.GhostedPlayers.Players, ghostTriggered)
		update.MutedPlayers.Players = removeTriggeredPlayers(update.MutedPlayers.Players, muteTriggered)
	}

	// One transaction per attempt: account metadata, profile storage write and
	// ServerProfile cache delete, via nk.MultiUpdate (evr_account.go). See the
	// community-values write above for why the two are not merged into one.
	updated, err := persistClientProfileUpdate(ctx, logger, p.nk, userID, profile, update)
	if err != nil {
		return fmt.Errorf("failed to update account profile: %w", err)
	}

	params.profile = updated
	StoreParams(ctx, params)
	return nil
}

// applyClientProfileUpdate copies the fields the client owns from update onto
// profile. It is the whole of the client's mutation, so it can be re-applied to
// a freshly loaded profile after a version conflict.
func applyClientProfileUpdate(profile *EVRProfile, update evr.ClientProfile) {
	profile.TeamName = update.TeamName
	profile.CombatLoadout = CombatLoadout{
		CombatWeapon:       update.CombatWeapon,
		CombatGrenade:      update.CombatGrenade,
		CombatDominantHand: update.CombatDominantHand,
		CombatAbility:      update.CombatAbility,
	}
	profile.LegalConsents = update.LegalConsents
	profile.GhostedPlayers = update.GhostedPlayers.Players
	profile.MutedPlayers = update.MutedPlayers.Players
	profile.NewUnlocks = update.NewUnlocks
	profile.CustomizationPOIs = update.Customization
}

// clientProfileUpdateLogMessage is the message of the one INFO record every
// client profile update writes in persistClientProfileUpdate.
const clientProfileUpdateLogMessage = "Client profile update"

// persistClientProfileUpdate applies update to profile and writes it, retrying
// on a storage version conflict by reloading the stored profile and re-applying
// the same update.
//
// It was a single EVRProfileUpdate. A conflict with any concurrent writer of the
// same key (the equip paths in evr_runtime_event_remotelogset.go and
// evr_pipeline_gameserver_loadout.go write it around the same moments) dropped
// the client's update, including a cleared new_unlocks, and nothing logged it.
//
// This is the only path a client's new_unlocks reaches storage, so it is where
// every update is logged: one INFO record per call, whatever the outcome. The
// before count is taken from the profile the replace last ran against, so after
// a conflict it is the reloaded list's, not the handler's stale copy's.
func persistClientProfileUpdate(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, userID string, profile *EVRProfile, update evr.ClientProfile) (*EVRProfile, error) {
	var storedBefore []int64
	apply := func(p *EVRProfile) error {
		storedBefore = append([]int64(nil), p.NewUnlocks...)
		applyClientProfileUpdate(p, update)
		return nil
	}
	_ = apply(profile) // cannot fail: it only copies fields, and the log below must run either way
	updated, err := evrProfileUpdateWithRetry(ctx, nk, userID, profile, apply)

	clearVersion := uint64(0)
	if update.Customization != nil {
		clearVersion = update.Customization.ClearNewUnlocksVersion
	}
	added, removed := newUnlocksDiff(storedBefore, update.NewUnlocks)
	outcome := "persisted"
	if err != nil {
		outcome = "not_persisted"
	}
	fields := []zap.Field{
		zap.String("user_id", userID),
		zap.String("operation", "UpdateClientProfile"),
		zap.Int("new_unlocks_sent", len(update.NewUnlocks)),
		zap.Int("new_unlocks_stored_before", len(storedBefore)),
		zap.Uint64("clear_new_unlocks_version", clearVersion),
		zap.Int64s("new_unlocks_added", added),
		zap.Int64s("new_unlocks_removed", removed),
		zap.String("outcome", outcome),
	}
	if err != nil {
		fields = append(fields, zap.Error(err))
	}
	logger.Info(clientProfileUpdateLogMessage, fields...)

	return updated, err
}

// newUnlocksDiff returns the values in sent that are not in stored (added) and
// the values in stored that are not in sent (removed), each in the order they
// appear in its own list. A value present in both is in neither.
func newUnlocksDiff(stored, sent []int64) (added, removed []int64) {
	storedSet := make(map[int64]struct{}, len(stored))
	for _, v := range stored {
		storedSet[v] = struct{}{}
	}
	sentSet := make(map[int64]struct{}, len(sent))
	for _, v := range sent {
		sentSet[v] = struct{}{}
	}
	for _, v := range sent {
		if _, ok := storedSet[v]; !ok {
			added = append(added, v)
		}
	}
	for _, v := range stored {
		if _, ok := sentSet[v]; !ok {
			removed = append(removed, v)
		}
	}
	return added, removed
}

// removeTriggeredPlayers filters out EvrIds that are in the triggered set.
func removeTriggeredPlayers(list []evr.EvrId, triggered map[string]bool) []evr.EvrId {
	if len(triggered) == 0 {
		return list
	}
	filtered := make([]evr.EvrId, 0, len(list))
	for _, id := range list {
		if !triggered[id.String()] {
			filtered = append(filtered, id)
		}
	}
	return filtered
}

func findNewlyAddedPlayers(oldList, newList []evr.EvrId) []evr.EvrId {
	oldSet := make(map[string]bool)
	for _, id := range oldList {
		oldSet[id.String()] = true
	}

	newlyAdded := make([]evr.EvrId, 0)
	for _, id := range newList {
		if !oldSet[id.String()] {
			newlyAdded = append(newlyAdded, id)
		}
	}
	return newlyAdded
}

// trackSpamActions detects repeated ghost or mute actions by an enforcer
// against the same target. Ghost spam → 1h suspension + kick from match;
// mute spam → kick from match (no suspension).
//
// Returns the set of target EvrIds that triggered a spam action so the caller
// can remove them from the enforcer's ghost/mute list.
func (p *EvrPipeline) trackSpamActions(
	ctx context.Context,
	logger *zap.Logger,
	params *SessionParameters,
	groupID string,
	operatorUserID string,
	actionType SpamActionType,
	oldList, newList []evr.EvrId,
) map[string]bool {
	newlyAdded := findNewlyAddedPlayers(oldList, newList)
	if len(newlyAdded) == 0 {
		return nil
	}

	triggered := make(map[string]bool)

	for _, targetEvrID := range newlyAdded {
		if !p.spamTracker.TrackAction(operatorUserID, targetEvrID, actionType) {
			continue
		}

		triggered[targetEvrID.String()] = true

		targetUserID, err := p.spamTracker.FindUserIDByEvrID(ctx, targetEvrID)
		if err != nil {
			logger.Warn("Failed to resolve target user for spam action",
				zap.String("action_type", string(actionType)),
				zap.String("operator_id", operatorUserID),
				zap.String("target_evr_id", targetEvrID.String()),
				zap.Error(err))
			continue
		}

		matchID, otherPlayers := p.spamTracker.BuildMatchContext(ctx, params.xpID)
		note := FormatSpamNote(actionType, targetEvrID, matchID, otherPlayers)

		go func(targetUID string, note string) {
			switch actionType {
			case SpamActionGhost:
				p.applyGhostSpamSuspension(ctx, logger, targetUID, operatorUserID, params.DiscordID(), groupID, note)
			case SpamActionMute:
				p.applyMuteSpamKick(ctx, logger, targetUID, operatorUserID, params.DiscordID(), groupID, note)
			}
		}(targetUserID, note)
	}

	return triggered
}

// applyGhostSpamSuspension suspends the target for GhostSuspendDuration (1h)
// and writes an enforcement journal record.
func (p *EvrPipeline) applyGhostSpamSuspension(
	ctx context.Context,
	logger *zap.Logger,
	targetUserID, operatorUserID, operatorDiscordID, groupID, note string,
) {
	applyGhostSpamSuspension(ctx, logger, p.nk, p.sessionRegistry, p.appBot, targetUserID, operatorUserID, operatorDiscordID, groupID, note)
}

// applyGhostSpamSuspension is the body of EvrPipeline.applyGhostSpamSuspension
// with its dependencies passed in, so a test can supply fakes for them.
func applyGhostSpamSuspension(
	ctx context.Context,
	logger *zap.Logger,
	nk runtime.NakamaModule,
	sessionRegistry SessionRegistry,
	appBot *DiscordAppBot,
	targetUserID, operatorUserID, operatorDiscordID, groupID, note string,
) {
	journal := NewGuildEnforcementJournal(targetUserID)
	if err := StorableRead(ctx, nk, targetUserID, journal, false); err != nil {
		logger.Error("Failed to read enforcement journal for ghost spam suspension",
			zap.String("target_user_id", targetUserID),
			zap.Error(err))
		// Continue with empty journal
	}

	record := journal.AddRecord(groupID, operatorUserID, operatorDiscordID,
		"Automated suspension: repeated ghost spam", note,
		false, false, GhostSuspendDuration)

	if err := SyncJournalAndProfileWithRetry(ctx, nk, targetUserID, journal); err != nil {
		logger.Error("Failed to save ghost spam suspension",
			zap.String("target_user_id", targetUserID),
			zap.Error(err))
		return
	}

	EnforceGuildSuspension(ctx, logger, nk, sessionRegistry, targetUserID, []string{groupID})

	auditMsg, err := appBot.LogAuditMessage(ctx, groupID,
		fmt.Sprintf("🚫 **Auto-suspend (1h)**: Enforcer <@%s> ghost-spammed player `%s` — %s",
			operatorDiscordID, targetUserID, note), false)
	if err != nil {
		logger.Warn("Failed to log ghost spam suspension audit", zap.Error(err))
	}

	// Tell the guilds that inherit this suspension (#818), after the source
	// guild's own audit line, skipping the channel that line went to.
	var postedChannelIDs []string
	if auditMsg != nil && auditMsg.ChannelID != "" {
		postedChannelIDs = append(postedChannelIDs, auditMsg.ChannelID)
	}
	appBot.notifyInheritingGuilds(ctx, logger, appBot.guildGroupRegistry.Get(groupID), record, targetUserID, "", postedChannelIDs)
}

// applyMuteSpamKick kicks the target from their match (no suspension, no disconnect)
// when mute spam is detected.
func (p *EvrPipeline) applyMuteSpamKick(
	ctx context.Context,
	logger *zap.Logger,
	targetUserID, operatorUserID, operatorDiscordID, groupID, note string,
) {
	// Kick from match only — do not disconnect sessions.
	matchID, _, err := GetMatchIDBySessionID(p.nk, uuid.FromStringOrNil(targetUserID))
	if err != nil || matchID.IsNil() {
		logger.Debug("Mute spam kick: player not in a match",
			zap.String("target_user_id", targetUserID))
	} else if err := KickPlayerFromMatch(ctx, p.nk, matchID, targetUserID); err != nil {
		logger.Error("Failed to kick player from match for mute spam",
			zap.String("operator_id", operatorUserID),
			zap.String("target_user_id", targetUserID),
			zap.Error(err))
		return
	}

	logger.Info("Player kicked from match due to mute spam",
		zap.String("target_user_id", targetUserID),
		zap.String("note", note))

	if _, err := p.appBot.LogAuditMessage(ctx, groupID,
		fmt.Sprintf("👢 **Auto-kick**: Enforcer <@%s> mute-spammed player `%s` — %s",
			operatorDiscordID, targetUserID, note), false); err != nil {
		logger.Warn("Failed to log mute spam kick audit", zap.Error(err))
	}
}

func (p *EvrPipeline) remoteLogSetv3(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.RemoteLogSet)
	if !ok {
		return fmt.Errorf("expected *evr.RemoteLogSet, got %T", in)
	}

	select {
	case p.remoteLogSem <- struct{}{}:
		go func() {
			defer func() { <-p.remoteLogSem }()
			if err := p.processRemoteLogSets(ctx, logger, session, request.EvrID, request); err != nil {
				logger.Error("Failed to process remote log set", zap.Error(err))
			}
		}()
	default:
		logger.Warn("RemoteLogSet processing at capacity, dropping")
	}

	return nil
}

func (p *EvrPipeline) documentRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.DocumentRequest)
	if !ok {
		return fmt.Errorf("expected *evr.DocumentRequest, got %T", in)
	}

	params, ok := LoadParams(ctx)
	if !ok {
		return errors.New("session parameters not found")
	}

	var document evr.Document
	var err error
	switch request.Type {
	case "eula":

		if !params.IsVR() {

			eulaVersion := params.profile.LegalConsents.EulaVersion
			gaVersion := params.profile.LegalConsents.GameAdminVersion
			document = evr.NewEULADocument(int(eulaVersion), int(gaVersion), request.Language, "https://github.com/EchoTools", "Blank EULA for NoVR clients. You should only see this once.")
			return session.SendEvrUnrequire(evr.NewDocumentSuccess(document))
		}

		key := "eula:vr:" + request.Language
		message := p.MessageCacheLoad(key)

		if message == nil {
			document, err = p.generateEULA(ctx, logger, request.Language)
			if err != nil {
				return fmt.Errorf("failed to get eula document: %w", err)
			}
			message = evr.NewDocumentSuccess(document)
			p.MessageCacheStore(key, message, time.Minute*1)
		}

		return session.SendEvrUnrequire(message)

	default:
		return fmt.Errorf("unknown document: %s,%s", request.Language, request.Type)
	}
}

// eulaDocumentLoadOrSeed reads the stored EULA for a language, seeding storage
// with the default document on a miss, and returns it with the timestamp that
// becomes its client-visible version.
//
// The seed commits through nk.MultiUpdate rather than nk.StorageWrite (#394
// task 2 — this was the login path's last raw StorageWrite). There is nothing
// to batch it WITH: it is a lone system-owned document written only on a read
// miss, and everything else in the login flow already commits through
// MultiUpdate. It goes through the same entry point anyway for the reason
// recorded on StorableWriteMany — MultiUpdate is the one call that can widen to
// carry account, wallet and delete operations, so a caller that later needs a
// bigger atomic unit does not change shape.
//
// An empty write UserID and SystemUserID are equivalent (runtime_go_nakama.go
// maps "" to uuid.Nil on both the StorageWrite and the MultiUpdate paths); the
// owner is now stated explicitly so the write visibly matches the read above it.
//
// Split out of generateEULA so it can be tested: EvrPipeline.nk is the concrete
// *RuntimeGoNakamaModule, and a test cannot substitute a double for it.
func eulaDocumentLoadOrSeed(ctx context.Context, nk runtime.NakamaModule, language string) (evr.EULADocument, time.Time, error) {
	key := fmt.Sprintf("eula,%s", language)
	document := evr.DefaultEULADocument(language)

	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: DocumentStorageCollection,
		Key:        key,
		UserID:     SystemUserID,
	}})
	if err != nil {
		return document, time.Time{}, fmt.Errorf("failed to read EULA: %w", err)
	}

	if len(objs) > 0 {
		if err := json.Unmarshal([]byte(objs[0].Value), &document); err != nil {
			return document, time.Time{}, fmt.Errorf("failed to unmarshal EULA: %w", err)
		}
		return document, objs[0].UpdateTime.AsTime().UTC(), nil
	}

	// The document does not exist yet. Seed it with the default.
	jsonBytes, err := json.Marshal(document)
	if err != nil {
		return document, time.Time{}, fmt.Errorf("failed to marshal EULA: %w", err)
	}

	if _, _, err := nk.MultiUpdate(ctx, nil, []*runtime.StorageWrite{{
		Collection:      DocumentStorageCollection,
		Key:             key,
		UserID:          SystemUserID,
		Value:           string(jsonBytes),
		PermissionRead:  0,
		PermissionWrite: 0,
	}}, nil, nil, false); err != nil {
		return document, time.Time{}, fmt.Errorf("failed to write EULA: %w", err)
	}

	return document, time.Now().UTC(), nil
}

func (p *EvrPipeline) generateEULA(ctx context.Context, logger *zap.Logger, language string) (evr.EULADocument, error) {
	document, ts, err := eulaDocumentLoadOrSeed(ctx, p.nk, language)
	if err != nil {
		return document, err
	}

	msg := document.Text
	maxLineCount := 7
	maxLineLength := 28
	// Split the message by newlines

	// trim the final newline
	msg = strings.TrimRight(msg, "\n")

	// Limit the EULA to 7 lines, and add '...' to the end of any line that is too long.
	lines := strings.Split(msg, "\n")
	if len(lines) > maxLineCount {
		logger.Warn("EULA too long", zap.Int("lineCount", len(lines)))
		lines = lines[:maxLineCount]
		lines = append(lines, "...")
	}

	// Cut lines at 18 characters
	for i, line := range lines {
		if len(line) > maxLineLength {
			logger.Warn("EULA line too long", zap.String("line", line), zap.Int("length", len(line)))
			lines[i] = line[:maxLineLength-3] + "..."
		}
	}

	msg = strings.Join(lines, "\n") + "\n"

	document.Version = ts.Unix()
	document.VersionGameAdmin = ts.Unix()

	document.Text = msg
	return document, nil
}

func (p *EvrPipeline) genericMessage(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.GenericMessage)
	if !ok {
		return fmt.Errorf("expected *evr.GenericMessage, got %T", in)
	}
	logger.Debug("Received generic message", zap.Any("message", request))

	/*

		msg := evr.NewGenericMessageNotify(request.MessageType, request.Session, request.RoomID, request.PartyData)

		if err := otherSession.SendEvr(msg); err != nil {
			return fmt.Errorf("failed to send generic message: %w", err)
		}

		if err := session.SendEvr(msg); err != nil {
			return fmt.Errorf("failed to send generic message success: %w", err)
		}

	*/
	return nil
}

// A profile update request is sent from the game server's login connection.
// It is sent 45 seconds before the sessionend is sent, right after the match ends.
func (p *EvrPipeline) userServerProfileUpdateRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.UserServerProfileUpdateRequest)
	if !ok {
		return fmt.Errorf("expected *evr.UserServerProfileUpdateRequest, got %T", in)
	}

	if data, err := json.MarshalIndent(in, "", "  "); err != nil {
		logger.Warn("Failed to marshal profile update request", zap.Error(err))
	} else if len(data) > 0 {
		logger.Debug("Received user server profile update request", zap.Any("update", in))
	}

	if err := session.SendEvr(evr.NewUserServerProfileUpdateSuccess(request.EvrID)); err != nil {
		logger.Warn("Failed to send UserServerProfileUpdateSuccess", zap.Error(err))
	}
	payload := &evr.UpdatePayload{}

	if err := json.Unmarshal(request.Payload, payload); err != nil {
		return fmt.Errorf("failed to unmarshal update payload: %w", err)
	}

	// Ignore anything but statistics updates.
	if payload.Update.Statistics == nil {
		return nil
	}

	mode := evr.Symbol(payload.MatchType)
	if mode == evr.ModeArenaPublic || mode == evr.ModeArenaPrivate {
		// Arena match stats are handled by EventRemoteLogSet
		return nil
	}

	matchID, err := NewMatchID(uuid.UUID(payload.SessionID), p.node)
	if err != nil {
		return fmt.Errorf("failed to generate matchID: %w", err)
	}
	// Validate the player was in the session
	label, err := MatchLabelByID(ctx, p.nk, matchID)
	if err != nil {
		return fmt.Errorf("failed to get match label: %w", err)
	}

	senderOperatorID := session.UserID()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
		defer cancel()

		if err := p.processUserServerProfileUpdate(ctx, logger, p.nk, senderOperatorID, request.EvrID, label, payload); err != nil {
			logger.Error("Failed to process user server profile update", zap.Error(err))
		}
	}()
	return nil
}

func (p *EvrPipeline) processUserServerProfileUpdate(ctx context.Context, logger *zap.Logger, nk runtime.NakamaModule, senderOperatorID uuid.UUID, evrID evr.EvrId, label *MatchLabel, payload *evr.UpdatePayload) error {
	// SEC-3: A server profile update is only legitimate when it comes from the
	// match's authoritative game server ("the game server's login connection").
	//
	// This is NOT the same session as label.GameServer.SessionID, so this check
	// deliberately does not compare raw session IDs. Proof (static analysis,
	// pre-nevr-runtime legacy sessionWS flow, current production path):
	//
	//  1. label.GameServer.SessionID is set from the WS session that handled the
	//     *registration* RPC: gameserverRegistrationRequest() builds the label via
	//     NewGameServerPresence(session.UserID(), session.id, ...) in
	//     evr_pipeline_gameserver.go:331, i.e. SessionID == the registering
	//     connection's own session.id.
	//  2. UserServerProfileUpdateRequest is explicitly documented as arriving over
	//     a *different* connection -- the game server's login connection, not its
	//     registration/server session:
	//       - dispatch table comment, evr_pipeline.go:574: "Broadcaster only via
	//         it's login connection" (predates SEC-3; introduced in 7a693b1f7).
	//       - handler doc comment, evr_pipeline_login.go:1478-1479: "A profile
	//         update request is sent from the game server's login connection. It
	//         is sent 45 seconds before the sessionend is sent, right after the
	//         match ends." (predates SEC-3; introduced by Andrew Bates in
	//         8f761168c, Aug 2024).
	//  3. EVR game servers, like EVR clients, run multiple WS connections that all
	//     derive identity from one login session rather than a single persistent
	//     socket: see the "secondary connection" model in evr_session.go
	//     (LobbySession doc comment, evr_session.go:21-22, and Secondary(),
	//     evr_session.go:119, which explicitly tracks the "server session" via
	//     params.serverSession separately from the login session).
	//  => Comparing raw session IDs would reject every legitimate stat update in
	//     production, exactly per the open risk this fix addresses.
	//
	// Authority is therefore checked against the operator that registered the
	// server: label.GameServer.OperatorID (the user id of the server, set to the
	// registering user in NewGameServerPresence, evr_gameserver_presence.go:122-123,
	// and used elsewhere as the server-host identity, e.g.
	// evr_runtime_rpc_match.go:236,310 and evr_discord_appbot.go:4744). That
	// operator identity is stable across all of a game server's WS connections
	// because each connection independently authenticates the same broadcaster
	// credentials (discordid+password / native login) to the same Nakama user id
	// -- see gameserverRegistrationRequest's pre-registration auth check,
	// evr_pipeline_gameserver.go:236.
	//
	// Compare it to the sender session's authenticated user id. Reject any sender
	// whose operator is not that game server's operator (or a nil operator),
	// otherwise any authenticated client could inject stats for a player in a live
	// non-arena match whose session ID it knows.
	if label.GameServer == nil || label.GameServer.OperatorID.IsNil() || senderOperatorID != label.GameServer.OperatorID {
		logger.Warn("Rejected server profile update from non-authoritative operator",
			zap.String("sender_operator_id", senderOperatorID.String()),
			zap.String("evr_id", evrID.String()),
			zap.String("mid", label.ID.String()))
		return nil
	}

	// Get the player's information
	playerInfo := label.GetPlayerByEvrID(evrID)

	// If the player isn't in the match, or isn't a player, do not update the stats
	if playerInfo == nil || (playerInfo.Team != BlueTeam && playerInfo.Team != OrangeTeam) {
		return fmt.Errorf("non-player profile update request: %s", evrID.String())
	}
	logger = logger.With(zap.String("player_uid", playerInfo.UserID), zap.String("player_sid", playerInfo.SessionID), zap.String("player_xpid", playerInfo.EvrID.String()))

	// If the player isn't a member of the group, do not update the stats
	profile, err := EVRProfileLoad(ctx, nk, playerInfo.UserID)
	if err != nil {
		return fmt.Errorf("failed to get account profile: %w", err)
	}
	groupIDStr := label.GetGroupID().String()

	if _, ok := profile.GetGroupDisplayName(groupIDStr); !ok {
		logger.Warn("Player is not a member of the group", zap.String("uid", playerInfo.UserID), zap.String("gid", groupIDStr))
		return nil
	}

	serviceSettings := ServiceSettings()

	// Update the player's statistics, if the service settings allow it
	if serviceSettings.DisableStatisticsUpdates {
		return nil
	}

	return SendEvent(ctx, nk, &EventServerProfileUpdate{
		UserID:      playerInfo.UserID,
		GroupID:     groupIDStr,
		DisplayName: playerInfo.DisplayName,
		Mode:        label.Mode,
		Update:      payload.Update,
	})
}

func (p *EvrPipeline) otherUserProfileRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.Message) error {
	request, ok := in.(*evr.OtherUserProfileRequest)
	if !ok {
		return fmt.Errorf("expected *evr.OtherUserProfileRequest, got %T", in)
	}

	tags := map[string]string{
		"error": "nil",
	}
	startTime := time.Now()

	defer func() {
		p.nk.metrics.CustomCounter("profile_request_count", tags, 1)
		p.nk.metrics.CustomTimer("profile_request_latency", tags, time.Since(startTime))
	}()

	params, ok := LoadParams(ctx)
	if !ok {
		tags["error"] = "session_params_not_found"
		logger.Warn("Session parameters not found")
		return nil
	}

	groupID := params.profile.GetActiveGroupID().String()
	modes := []evr.Symbol{evr.ModeArenaPublic, evr.ModeCombatPublic}
	dailyWeeklyMode := evr.ModeArenaPublic

	// Load the server profile by XPID from storage (returns raw JSON), generating if not found
	data, _, err := ServerProfileLoadByXPID(ctx, logger, p.db, p.nk, request.EvrId, groupID, modes, dailyWeeklyMode)
	if err != nil || data == nil {
		// The request names the player by Discord id, which is the id friends and parties use.
		// The platform in the EvrId is whatever the asking client is, so find the player by
		// Discord id and load the profile under an EvrId they are actually stored as.
		if xpID, ok := p.xpIDForDiscordAccount(ctx, request.EvrId.AccountId); ok && xpID != request.EvrId {
			data, _, err = ServerProfileLoadByXPID(ctx, logger, p.db, p.nk, xpID, groupID, modes, dailyWeeklyMode)
		}
	}
	// A miss is answered, not dropped: the client keeps the player's page open until the request
	// resolves, so silence left a friend's page blank forever.
	if err != nil {
		tags["error"] = "failed_load_profile"
		logger.Debug("Profile not found for XPID", zap.Error(err), zap.String("evrId", request.EvrId.String()))
		return SendEVRMessages(session, false, evr.NewOtherUserProfileFailure(request.EvrId, http.StatusNotFound, "profile not found"))
	} else if data == nil {
		tags["error"] = "profile_not_found"
		logger.Warn("Profile does not exist in storage.", zap.String("evrId", request.EvrId.String()))
		return SendEVRMessages(session, false, evr.NewOtherUserProfileFailure(request.EvrId, http.StatusNotFound, "profile not found"))
	}

	/*
		// If this user is an Enforcer let them see how many times that player has been reported in the past week
		params, ok := LoadParams(ctx)
		if !ok {
			return errors.New("session parameters not found")
		}

		userID := session.userID.String()
		groupID := params.profile.GetActiveGroupID().String()

		if gg := p.guildGroupRegistry.Get(groupID); gg != nil {
			if gg.EnableEnforcementCountInNames && gg.IsEnforcer(userID) {
				serverProfile := &evr.ServerProfile{}
				if err := json.Unmarshal(data, serverProfile); err != nil {
					logger.Error("Failed to unmarshal server profile", zap.Error(err))
					return fmt.Errorf("failed to unmarshal server profile: %w", err)
				}

				if targetUserID, err := GetUserIDByDeviceID(ctx, p.db, request.EvrId.String()); err != nil {
					logger.Error("Failed to get user ID by device ID", zap.Error(err))
				} else if targetUserID != "" {
					count := 0
					// Get the number of reports for this user in the last week
					if journals, err := EnforcementJournalSearch(ctx, p.nk, []string{targetUserID}); err != nil {
						logger.Error("Failed to search for enforcement records", zap.Error(err))
					} else if len(journals) > 0 {
						for _, journal := range journals {
							for _, r := range journal.GroupRecords(groupID) {
								if journal.IsVoid(groupID, r.ID) {
									continue
								}
								// Show all reports for the past week
								if r.CreatedAt.After(time.Now().Add(-time.Hour * 24 * 7)) {
									count += 1
								}
							}
						}
					}
					if count > 0 {
						// Add the count to the players display name
						serverProfile.DisplayName = fmt.Sprintf("%s [%d]", serverProfile.DisplayName, count)

						data, err = json.Marshal(serverProfile)
						if err != nil {
							logger.Error("Failed to marshal server profile", zap.Error(err))
							return fmt.Errorf("failed to marshal server profile: %w", err)
						}
					}
				}
			}
		}
	*/

	response := &evr.OtherUserProfileSuccess{
		EvrId:             request.EvrId,
		ServerProfileJSON: data,
	}

	p.nk.metrics.CustomGauge("profile_size_bytes", nil, float64(len(data)))

	if err := session.SendEvr(response); err != nil {
		tags["error"] = "failed_send_profile"
		logger.Warn("Failed to send OtherUserProfileSuccess", zap.Error(err))
	}

	return nil
}

func MatchIDsByEvrID(ctx context.Context, nk runtime.NakamaModule, evrID evr.EvrId) ([]MatchID, error) {
	presences, err := nk.StreamUserList(StreamModeService, evrID.UUID().String(), "", StreamLabelMatchService, false, true)
	if err != nil {
		return nil, fmt.Errorf("failed to get user stream: %w", err)
	}

	matchIDs := make([]MatchID, 0, len(presences))
	for _, presence := range presences {
		if matchID, err := MatchIDFromString(presence.GetStatus()); err != nil {
			continue
		} else {
			matchIDs = append(matchIDs, matchID)
		}
	}
	return matchIDs, nil
}
