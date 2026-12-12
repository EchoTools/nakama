package evr

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"

	"github.com/gofrs/uuid/v5"
)

type LobbyType byte

const (
	PublicLobby     LobbyType = iota // An active public lobby
	PrivateLobby                     // An active private lobby
	UnassignedLobby                  // An unloaded lobby
)

const (
	TeamUnassigned int = iota - 1
	TeamBlue
	TeamOrange
	TeamSpectator
	TeamSocial
	TeamModerator
)

var (
	ModeUnloaded        Symbol = ToSymbol("")                      // Unloaded Lobby
	ModeSocialPublic    Symbol = ToSymbol("social_2.0")            // Public Social Lobby
	ModeSocialPrivate   Symbol = ToSymbol("social_2.0_private")    // Private Social Lobby
	ModeSocialNPE       Symbol = ToSymbol("social_2.0_npe")        // Social Lobby NPE
	ModeArenaPublic     Symbol = ToSymbol("echo_arena")            // Public Echo Arena
	ModeArenaPrivate    Symbol = ToSymbol("echo_arena_private")    // Private Echo Arena
	ModeArenaTournment  Symbol = ToSymbol("echo_arena_tournament") // Echo Arena Tournament
	ModeArenaPublicAI   Symbol = ToSymbol("echo_arena_public_ai")  // Public Echo Arena AI
	ModeArenaPracticeAI Symbol = ToSymbol("echo_arena_practice")   // Echo Arena Practice

	ModeEchoCombatTournament Symbol = ToSymbol("echo_combat_tournament") // Echo Combat Tournament
	ModeCombatPublic         Symbol = ToSymbol("echo_combat")            // Echo Combat
	ModeCombatPrivate        Symbol = ToSymbol("echo_combat_private")    // Private Echo Combat

	LevelUnloaded     Symbol = Symbol(0)                          // Unloaded Lobby
	LevelSocial       Symbol = ToSymbol("mpl_lobby_b2")           // Social Lobby
	LevelSocialXMAS   Symbol = ToSymbol("mpl_lobby_xmas")         // Social Lobby Xmas (a CDN level, not in StockLevels)
	LevelUnspecified  Symbol = Symbol(0xffffffffffffffff)         // Unspecified Level
	LevelArena        Symbol = ToSymbol("mpl_arena_a")            // Echo Arena
	ModeArenaTutorial Symbol = ToSymbol("mpl_tutorial_arena")     // Echo Arena Tutorial
	LevelFission      Symbol = ToSymbol("mpl_combat_fission")     // Echo Combat
	LevelCombustion   Symbol = ToSymbol("mpl_combat_combustion")  // Echo Combat
	LevelDyson        Symbol = ToSymbol("mpl_combat_dyson")       // Echo Combat
	LevelGauss        Symbol = ToSymbol("mpl_combat_gauss")       // Echo Combat
	LevelPebbles      Symbol = ToSymbol("mpl_combat_pebbles")     // Echo Combat
	LevelPtyPebbles   Symbol = ToSymbol("pty_mpl_combat_pebbles") // Echo Combat

	AllModes = []Symbol{
		ModeSocialPublic,
		ModeSocialPrivate,
		ModeSocialNPE,
		ModeArenaPublic,
		ModeArenaPrivate,
		ModeArenaTournment,
		ModeArenaPublicAI,
		ModeArenaPracticeAI,
		ModeEchoCombatTournament,
		ModeCombatPublic,
		ModeCombatPrivate,
	}
	PrivateModes = []Symbol{
		ModeSocialPrivate,
		ModeSocialNPE,
		ModeArenaPrivate,
		ModeArenaPracticeAI,
		ModeCombatPrivate,
	}

	PublicModes = []Symbol{
		ModeSocialPublic,
		ModeArenaPublic,
		ModeArenaPublicAI,
		ModeCombatPublic,
		ModeEchoCombatTournament,
	}
	// Valid levels by game mode
	LevelsByMode = map[Symbol][]Symbol{
		ModeArenaPublic:          {LevelArena},
		ModeArenaPrivate:         {LevelArena},
		ModeArenaTournment:       {LevelArena},
		ModeArenaPublicAI:        {LevelArena},
		ModeArenaTutorial:        {LevelArena},
		ModeSocialPublic:         {LevelSocial, LevelSocialXMAS},
		ModeSocialPrivate:        {LevelSocial, LevelSocialXMAS},
		ModeSocialNPE:            {LevelSocial, LevelSocialXMAS},
		ModeCombatPublic:         {LevelCombustion, LevelDyson, LevelFission, LevelGauss},
		ModeCombatPrivate:        {LevelCombustion, LevelDyson, LevelFission, LevelGauss},
		ModeEchoCombatTournament: {LevelCombustion, LevelDyson, LevelFission, LevelGauss},
	}

	// StockLevels are the levels the stock game client ships with. Every other level, mpl_lobby_xmas among
	// them, is a CDN level: only nevr-runtime 7.0.0 or newer can load or host it. A level in LevelsByMode is
	// not stock by being there; the first level of each mode's list is stock and is the one an unset social
	// level becomes.
	StockLevels = []Symbol{LevelSocial, LevelArena, LevelCombustion, LevelDyson, LevelFission, LevelGauss}

	// Valid roles for the game mode
	RolesByMode = map[Symbol][]int{
		ModeCombatPublic:  {TeamBlue, TeamOrange, TeamSpectator, TeamModerator},
		ModeArenaPublic:   {TeamBlue, TeamOrange, TeamSpectator, TeamModerator},
		ModeCombatPrivate: {TeamBlue, TeamOrange, TeamSpectator, TeamModerator},
		ModeArenaPrivate:  {TeamBlue, TeamOrange, TeamSpectator, TeamModerator},
		ModeSocialPublic:  {TeamSocial, TeamModerator},
		ModeSocialPrivate: {TeamSocial, TeamModerator},
	}

	// Roles that may be specified by the player when finding/joining a lobby session.
	AlignmentsByMode = map[Symbol][]int{
		ModeCombatPublic:  {TeamUnassigned, TeamSpectator},
		ModeArenaPublic:   {TeamUnassigned, TeamSpectator},
		ModeCombatPrivate: {TeamUnassigned, TeamSpectator, TeamBlue, TeamOrange},
		ModeArenaPrivate:  {TeamUnassigned, TeamSpectator, TeamBlue, TeamOrange},
		ModeSocialPublic:  {TeamUnassigned, TeamModerator, TeamSocial},
		ModeSocialPrivate: {TeamUnassigned, TeamModerator, TeamSocial},
	}
)

// IsStockLevel reports whether level ships with the stock game client (StockLevels).
func IsStockLevel(level Symbol) bool {
	return slices.Contains(StockLevels, level)
}

// StockLevelsByMode is the mode's levels that ship with the stock game client, in LevelsByMode order: the
// levels an unset level may become, so no one is put on a CDN level they did not ask for.
func StockLevelsByMode(mode Symbol) []Symbol {
	var stock []Symbol
	for _, level := range LevelsByMode[mode] {
		if IsStockLevel(level) {
			stock = append(stock, level)
		}
	}
	return stock
}

// RandomLevelByMode returns a random stock level for the given game mode.
// math/rand is fine here: this is non-security game-logic randomness
// (level selection for matches). Predictability has no security impact.
func RandomLevelByMode(mode Symbol) Symbol {
	levels := StockLevelsByMode(mode)
	if len(levels) == 0 {
		return LevelUnspecified
	}
	return levels[rand.Intn(len(levels))]
}

type GameServerSessionStart struct {
	MatchID     uuid.UUID            // The identifier for the game server session to start.
	GroupID     uuid.UUID            // TODO: Unverified, suspected to be channel UUID.
	PlayerLimit byte                 // The maximum amount of players allowed to join the lobby.
	LobbyType   byte                 // The type of lobby
	Settings    LobbySessionSettings // The JSON settings associated with the session.
	Entrants    []EntrantDescriptor  // Information regarding entrants (e.g. including offline/local player ids, or AI bot platform ids).
}

func (s *GameServerSessionStart) String() string {
	return fmt.Sprintf("%T(session_id=%s, player_limit=%d, mode=%s, level=%s)",
		s, s.MatchID, s.PlayerLimit, ToSymbol(s.Settings.Mode).Token(), ToSymbol(s.Settings.Level).Token())
}

func NewGameServerSessionStart(sessionID uuid.UUID, channel uuid.UUID, playerLimit uint8, lobbyType uint8, appID string, mode Symbol, level Symbol, features []string, entrants []EvrId) *GameServerSessionStart {
	descriptors := make([]EntrantDescriptor, len(entrants))
	for i, entrant := range entrants {
		descriptors[i] = *NewEntrantDescriptor(entrant)
	}

	return &GameServerSessionStart{
		MatchID:     sessionID,
		GroupID:     channel,
		PlayerLimit: byte(playerLimit),
		LobbyType:   byte(lobbyType),
		Settings:    *NewSessionSettings(appID, mode, level, features),
		Entrants:    descriptors,
	}
}

type LobbySessionSettings struct {
	AppID             string   `json:"appid"`
	Mode              int64    `json:"gametype"`
	Level             int64    `json:"level"`
	SupportedFeatures []string `json:"features,omitempty"` // Optional supported features for the session
}

func (s *LobbySessionSettings) MarshalJSON() ([]byte, error) {
	if s.Level == 0 {
		s.Level = int64(LevelUnspecified)
	}
	type Alias LobbySessionSettings
	return json.Marshal(&struct {
		Level int64 `json:"level"`
		*Alias
	}{
		Level: s.Level,
		Alias: (*Alias)(s),
	})
}

func (s *LobbySessionSettings) UnmarshalJSON(data []byte) error {
	type Alias LobbySessionSettings
	aux := &struct {
		*Alias
	}{
		Alias: (*Alias)(s),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	s.Level = aux.Level
	s.AppID = aux.AppID
	s.Mode = aux.Mode
	s.SupportedFeatures = aux.SupportedFeatures
	// Match MarshalJSON behavior: treat zero as unspecified.
	if s.Level == 0 {
		s.Level = int64(LevelUnspecified)
	}
	return nil
}

func NewSessionSettings(appID string, mode Symbol, level Symbol, features []string) *LobbySessionSettings {
	if level == 0 {
		level = LevelUnspecified
	}
	settings := LobbySessionSettings{
		AppID:             appID,
		Mode:              int64(mode),
		Level:             int64(level),
		SupportedFeatures: features,
	}
	if level != 0 {
		l := int64(level)
		settings.Level = l
	}
	return &settings
}

func (s *LobbySessionSettings) String() string {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Sprintf("<marshal error: %v>", err)
	}
	return string(b)
}

type EntrantDescriptor struct {
	Unk0  uuid.UUID
	EvrID EvrId
	Flags uint64
}

func (m *EntrantDescriptor) String() string {
	return fmt.Sprintf("EREntrantDescriptor(unk0=%s, player_id=%s, flags=%d)", m.Unk0, m.EvrID.String(), m.Flags)
}

func NewEntrantDescriptor(playerId EvrId) *EntrantDescriptor {
	return &EntrantDescriptor{
		Unk0:  uuid.Must(uuid.NewV4()),
		EvrID: playerId,
		Flags: 0x0044BB8000,
	}
}

// RandomBotEntrantDescriptor creates a bot entrant with a random account ID.
// math/rand is fine here: bot IDs are opaque game identifiers, not secrets.
func RandomBotEntrantDescriptor() EntrantDescriptor {
	botuuid, _ := uuid.NewV4()
	return EntrantDescriptor{
		Unk0:  botuuid,
		EvrID: EvrId{PlatformCode: BOT, AccountId: rand.Uint64()},
		Flags: 0x0044BB8000,
	}
}

const MaxSessionStartEntrants = 16

func (m *GameServerSessionStart) Stream(s *EasyStream) error {
	finalStructCount := byte(len(m.Entrants))
	pad1 := byte(0)
	return RunErrorFunctions([]func() error{
		func() error { return s.StreamGUID(&m.MatchID) },
		func() error { return s.StreamGUID(&m.GroupID) },
		func() error { return s.StreamByte(&m.PlayerLimit) },
		func() error { return s.StreamNumber(binary.LittleEndian, &finalStructCount) },
		func() error { return s.StreamByte(&m.LobbyType) },
		func() error { return s.StreamByte(&pad1) },
		func() error { return s.StreamJson(&m.Settings, true, NoCompression) },
		func() error {
			if s.Mode == DecodeMode {
				if int(finalStructCount) > MaxSessionStartEntrants {
					return fmt.Errorf("entrant count %d exceeds maximum %d", finalStructCount, MaxSessionStartEntrants)
				}
				m.Entrants = make([]EntrantDescriptor, finalStructCount)
			}
			for i := range m.Entrants {
				err := RunErrorFunctions([]func() error{
					func() error { return s.StreamGUID(&m.Entrants[i].Unk0) },
					func() error { return s.StreamStruct(&m.Entrants[i].EvrID) },
					func() error { return s.StreamNumber(binary.LittleEndian, &m.Entrants[i].Flags) },
				})
				if err != nil {
					return err
				}
			}
			return nil
		},
	})
}
