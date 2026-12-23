package main

// Custom rooms, legend selection, level select, and matchmaking queues for the
// user server. Wire layouts match the Switch 10.11 LinkUpdater read/write
// handlers (see docs/protocol.md).

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"sync"

	"openpak/brawlhalla/netlib"
	"openpak/brawlhalla/redact"
)

// Client constants from LinkUpdater_obj::__boot.
const (
	platformNone   uint32 = 0
	platformSteam  uint32 = 1
	platformPS4    uint32 = 2
	platformSwitch uint32 = 3
	platformXB1    uint32 = 4

	groupRemovedBanned           uint32 = 1
	groupRemovedKicked           uint32 = 2
	groupRemovedPlaylistNotExist uint32 = 3

	// LevelSelectMode enum indices (CustomGameData+0x90).
	levelSelectVoting         uint16 = 0
	levelSelectStriking       uint16 = 1
	levelSelectSnakeStriking  uint16 = 2
	levelSelectTourneyStrike  uint16 = 3
	levelSelectRandom         uint16 = 4

	defaultLevelID uint32 = 1
)

// heroSelection is one legend slot in a player's or bot's loadout.
type heroSelection struct {
	IsRandom    bool
	IsBaseHero  bool
	HeroID      uint32
	CostumeID   uint32
	RuneIndex   uint32
	WeaponSkins uint32
	HeroLevel   uint32
	XPPercent   uint32
}

// roomPlayer is a human (primary or local guest) slot in a custom or matchmaking room.
type roomPlayer struct {
	User           *userConn // owning TCP connection
	UserID         uint32
	Name           string
	ClanName       string
	ClanTier       uint32
	PlatformID     uint32
	SubPlatformID  uint32
	PlatformUserID string
	GuestIndex     uint32 // 0 for primary player
	InputIndex     uint32 // local controller/input index
	Team           uint32
	Locked         uint32 // 0 = selecting, 1 = locked/ready
	ColorID        uint32
	SpawnBotID     uint32
	CompanionID    uint32
	EmitterGroupID uint32
	AvatarID       uint16
	PodiumID       uint32
	MonikerID      uint16
	Flag           bool
	Heroes         []heroSelection
	Handicap       netlib.HandicapSettings
}

// roomBot is an AI slot in a custom room.
type roomBot struct {
	BotIndex   uint32
	Difficulty uint32
	Team       uint32
	Locked     uint32
	ColorID    uint32
	SpawnBotID uint32
	Heroes     []heroSelection
	Handicap   netlib.HandicapSettings
}

// roomSpectator is a user watching a custom room from the lobby.
type roomSpectator struct {
	User           *userConn
	UserID         uint32
	PlatformID     uint32
	Name           string
	PlatformUserID string
}

// customRoom holds live state for an online custom lobby or matchmaking party.
type customRoom struct {
	ID               uint32
	RegionID         uint32
	PlaylistID       uint32 // 0 = custom room, non-zero = matchmaking playlist
	CustomGameTypeID uint32
	ExtraMode        uint16
	Settings         netlib.GameSettings
	PrivacyFlags     uint32
	PrivacyByte      byte
	Description      string
	LevelSelectMode  uint16
	Field98          bool
	HandicapsEnabled bool
	LeaderID         uint32

	Players    []*roomPlayer
	Bots       []*roomBot
	Spectators []*roomSpectator
	Banned     map[uint32]bool

	InLevelSelect bool
	LevelVotes    map[uint32]uint32 // key: userID<<8 | inputIndex -> levelID
	StruckLevels  map[uint32]bool
	DoneStriking  map[uint32]bool // key: userID<<8 | inputIndex
	ChosenLevelID uint32

	InQueue bool
}

func (r *customRoom) isPublic() bool {
	return r.PlaylistID == 0 && r.PrivacyFlags == 0 && r.PrivacyByte == 0
}

func (r *customRoom) maxPlayers() int {
	if r.Settings.MaxPlayers == 0 {
		return 4
	}
	return int(r.Settings.MaxPlayers)
}

func (r *customRoom) totalSlots() int {
	return len(r.Players) + len(r.Bots)
}

func (r *customRoom) findPlayer(userID, inputIndex uint32) (*roomPlayer, int) {
	for i, p := range r.Players {
		if p.UserID == userID && p.InputIndex == inputIndex {
			return p, i
		}
	}
	return nil, -1
}

func (r *customRoom) findBot(botIndex uint32) (*roomBot, int) {
	for i, b := range r.Bots {
		if b.BotIndex == botIndex {
			return b, i
		}
	}
	return nil, -1
}

func (r *customRoom) findSpectator(userID uint32) (*roomSpectator, int) {
	for i, s := range r.Spectators {
		if s.UserID == userID {
			return s, i
		}
	}
	return nil, -1
}

func (r *customRoom) hasUser(userID uint32) bool {
	for _, p := range r.Players {
		if p.UserID == userID {
			return true
		}
	}
	for _, s := range r.Spectators {
		if s.UserID == userID {
			return true
		}
	}
	return false
}

func (r *customRoom) uniqueUsers() []*userConn {
	seen := make(map[uint32]struct{}, len(r.Players)+len(r.Spectators))
	out := make([]*userConn, 0, len(r.Players)+len(r.Spectators))
	for _, p := range r.Players {
		if p.User == nil {
			continue
		}
		if _, ok := seen[p.UserID]; !ok {
			seen[p.UserID] = struct{}{}
			out = append(out, p.User)
		}
	}
	for _, s := range r.Spectators {
		if s.User == nil {
			continue
		}
		if _, ok := seen[s.UserID]; !ok {
			seen[s.UserID] = struct{}{}
			out = append(out, s.User)
		}
	}
	return out
}

func (r *customRoom) broadcast(pkt *netlib.Packet, exceptUserID uint32) {
	for _, u := range r.uniqueUsers() {
		if exceptUserID != 0 && u.brawlhallaID == exceptUserID {
			continue
		}
		if err := u.sendAsync(pkt); err != nil {
			log.Printf("[room %d] send pkt %d to %s: %s", r.ID, pkt.Type, u.tag, redact.Err(err))
		}
	}
}

func (r *customRoom) heroesPerPlayer() uint32 {
	for _, p := range r.Players {
		if len(p.Heroes) > 0 {
			return uint32(len(p.Heroes))
		}
	}
	return 1
}

// roomManager coordinates custom rooms and matchmaking queues across all user connections.
type roomManager struct {
	mu       sync.Mutex
	nextID   uint32
	rooms    map[uint32]*customRoom
	userRoom map[uint32]uint32   // brawlhallaID -> roomID
	queues   map[uint32][]uint32 // playlistID -> ordered roomIDs waiting in queue
	gs       *gameServer
}

func newRoomManager(gs *gameServer) *roomManager {
	return &roomManager{
		nextID:   100000,
		rooms:    make(map[uint32]*customRoom),
		userRoom: make(map[uint32]uint32),
		queues:   make(map[uint32][]uint32),
		gs:       gs,
	}
}

func (m *roomManager) newPlayerSlot(u *userConn, guestIdx, inputIdx uint32) *roomPlayer {
	name := u.playerName()
	baasID := ""
	if u.player != nil {
		baasID = u.player.BaasUserID
	}
	return &roomPlayer{
		User:           u,
		UserID:         u.brawlhallaID,
		Name:           name,
		PlatformID:     platformSwitch,
		PlatformUserID: baasID,
		GuestIndex:     guestIdx,
		InputIndex:     inputIdx,
		Team:           0,
		Heroes: []heroSelection{{
			IsRandom:   false,
			IsBaseHero: true,
			HeroID:     3, // default starter legend
			HeroLevel:  1,
		}},
	}
}

// --- Bitstream encoders for server->client room packets ---

// writeSettings encodes LinkUpdater_obj::ReadSettings (0x8a9ca0).
func writeSettings(w *netlib.Writer, r *customRoom) {
	w.UnsignedInt(r.PlaylistID)
	w.UnsignedInt(r.CustomGameTypeID)
	if r.PlaylistID == 0 {
		w.UnsignedShort(r.ExtraMode)
		r.Settings.WriteTo(w)
	}
	w.UnsignedInt(r.PrivacyFlags)
	w.Byte(r.PrivacyByte)
	w.UnsignedShort(r.LevelSelectMode)
	w.Bool(r.Field98)
	w.Bool(r.HandicapsEnabled)
}

// writePlayerInfo encodes LinkUpdater_obj::ReadPlayerInfo (0x8a88a0) for a human slot.
func writePlayerInfo(w *netlib.Writer, p *roomPlayer) {
	w.Bool(false) // isBot = false
	w.UnsignedInt(p.UserID)
	w.String(p.Name)
	w.String(p.ClanName)
	w.UnsignedInt(p.ClanTier)
	w.UnsignedInt(p.PlatformID)
	w.UnsignedInt(p.SubPlatformID)
	w.String(p.PlatformUserID)
	w.UnsignedInt(p.GuestIndex)
	w.UnsignedInt(p.InputIndex)
	w.UnsignedInt(p.Team)
	w.UnsignedInt(p.Locked)
	w.UnsignedInt(p.ColorID)
	w.UnsignedInt(p.SpawnBotID)
	w.UnsignedInt(p.CompanionID)
	w.UnsignedInt(p.EmitterGroupID)
	w.UnsignedShort(p.AvatarID)
	w.UnsignedInt(p.PodiumID)
	w.UnsignedShort(p.MonikerID)
	w.Bool(p.Flag)
	w.UnsignedInt(uint32(len(p.Heroes)))
	for _, h := range p.Heroes {
		w.Bool(h.IsRandom)
		w.Bool(h.IsBaseHero)
		w.UnsignedInt(h.HeroID)
		w.UnsignedInt(h.CostumeID)
		w.UnsignedInt(h.RuneIndex)
		w.UnsignedInt(h.WeaponSkins)
		w.UnsignedInt(h.HeroLevel)
		w.UnsignedInt(h.XPPercent)
	}
}

// writeBotPlayerInfo encodes LinkUpdater_obj::ReadPlayerInfo (0x8a88a0) for a bot slot.
func writeBotPlayerInfo(w *netlib.Writer, b *roomBot) {
	w.Bool(true) // isBot = true
	w.UnsignedInt(b.BotIndex)
	w.UnsignedInt(b.Team)
	w.UnsignedInt(b.Locked)
	w.UnsignedInt(b.ColorID)
	w.UnsignedInt(b.SpawnBotID)
	w.UnsignedInt(0) // companionID
	w.UnsignedInt(0) // emitterGroupID
	w.UnsignedShort(0)
	w.UnsignedInt(0)
	w.UnsignedShort(0)
	w.Bool(false)
	w.UnsignedInt(uint32(len(b.Heroes)))
	for _, h := range b.Heroes {
		w.Bool(h.IsRandom)
		w.Bool(h.IsBaseHero)
		w.UnsignedInt(h.HeroID)
		w.UnsignedInt(h.CostumeID)
		w.UnsignedInt(h.RuneIndex)
		w.UnsignedInt(h.WeaponSkins)
		w.UnsignedInt(h.HeroLevel)
		w.UnsignedInt(h.XPPercent)
	}
}

// encodeCustomGameJoined builds CUSTOM_GAME_RECV_JOINED (2445),
// read by LinkUpdater_obj::ReadCustomGameReceiveJoined (0x8a93a0).
func encodeCustomGameJoined(r *customRoom, isSpectator bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvJoined)
	w := &pk.W
	w.UnsignedInt(r.ID)
	w.UnsignedInt(r.RegionID)
	writeSettings(w, r)
	w.Bool(false) // local_158
	w.UnsignedInt(r.LeaderID)
	w.Bool(isSpectator)
	w.Bool(false) // local_15c
	w.Bool(false) // local_154
	w.UnsignedInt(0)
	w.String(r.Description)
	w.Bool(false) // field_78

	// Bool-prefixed list of human players.
	for _, p := range r.Players {
		w.Bool(true)
		writePlayerInfo(w, p)
		if r.HandicapsEnabled {
			p.Handicap.WriteTo(w)
		}
	}
	w.Bool(false)

	// Bool-prefixed list of bots.
	for _, b := range r.Bots {
		w.Bool(true)
		w.UnsignedInt(b.Difficulty)
		hasHero := len(b.Heroes) > 0
		w.Bool(hasHero)
		if !hasHero {
			w.UnsignedInt(b.Team)
			w.UnsignedInt(b.Locked)
		} else {
			writeBotPlayerInfo(w, b)
		}
		if r.HandicapsEnabled {
			b.Handicap.WriteTo(w)
		}
	}
	w.Bool(false)

	// Bool-prefixed list of pending invites (empty).
	w.Bool(false)

	// Bool-prefixed list of spectators.
	for _, s := range r.Spectators {
		w.Bool(true)
		w.UnsignedInt(s.UserID)
		w.UnsignedInt(s.PlatformID)
		w.String(s.Name)
		w.String(s.PlatformUserID)
	}
	w.Bool(false)
	return pk.Finish()
}

// writeGroupHeroData encodes LinkUpdater_obj::ReadGroupHeroData (0x8aea50).
func writeGroupHeroData(w *netlib.Writer, r *customRoom) {
	heroCount := r.heroesPerPlayer()
	w.UnsignedInt(heroCount)
	for _, p := range r.Players {
		w.Bool(true)
		w.UnsignedInt(p.UserID)
		w.UnsignedInt(p.InputIndex)
		w.UnsignedInt(p.ColorID)
		for i := uint32(0); i < heroCount; i++ {
			var h heroSelection
			if int(i) < len(p.Heroes) {
				h = p.Heroes[i]
			} else {
				h = heroSelection{HeroID: 3, IsBaseHero: true}
			}
			w.Bool(h.IsRandom)
			w.UnsignedInt(h.HeroID)
			w.UnsignedInt(h.CostumeID)
			w.UnsignedInt(h.RuneIndex)
			w.UnsignedInt(h.WeaponSkins)
		}
	}
	w.Bool(false)
}

func encodeCustomGameSettings(r *customRoom) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvSettings)
	writeSettings(&pk.W, r)
	return pk.Finish()
}

func encodeAnnounceHumanJoin(p *roomPlayer, promoted bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameAnnounceJoin)
	pk.W.Bool(false)
	writePlayerInfo(&pk.W, p)
	pk.W.Bool(promoted)
	return pk.Finish()
}

func encodeAnnounceBotJoin(b *roomBot) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameAnnounceJoin)
	pk.W.Bool(true)
	pk.W.UnsignedInt(b.Difficulty)
	pk.W.UnsignedInt(b.Team)
	pk.W.UnsignedInt(b.Locked)
	return pk.Finish()
}

func encodeCustomGameLeaveHuman(userID, inputIndex uint32, silent bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvLeave)
	pk.W.Bool(false)
	pk.W.UnsignedInt(userID)
	pk.W.UnsignedInt(inputIndex)
	pk.W.Bool(silent)
	return pk.Finish()
}

func encodeCustomGameLeaveBot() *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvLeave)
	pk.W.Bool(true)
	return pk.Finish()
}

func encodeCustomRecvCharacter(p *roomPlayer, clearPending bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvCharacter)
	writePlayerInfo(&pk.W, p)
	pk.W.Bool(clearPending)
	return pk.Finish()
}

func encodeCustomRecvBotCharacter(b *roomBot, clearPending bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvCharacter)
	writeBotPlayerInfo(&pk.W, b)
	pk.W.Bool(clearPending)
	return pk.Finish()
}

func encodeCustomRecvUnselectChar(isBot bool, userID, idx uint32, release, flag bool) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvUnselectChar)
	pk.W.Bool(isBot)
	if !isBot {
		pk.W.UnsignedInt(userID)
	}
	pk.W.UnsignedInt(idx)
	pk.W.Bool(release)
	pk.W.Bool(flag)
	return pk.Finish()
}

func encodeCustomRecvTeam(isBot bool, idOrBotIdx, team, inputIdx uint32) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvTeam)
	pk.W.Bool(isBot)
	pk.W.UnsignedInt(idOrBotIdx)
	pk.W.UnsignedInt(team)
	if !isBot {
		pk.W.UnsignedInt(inputIdx)
	}
	return pk.Finish()
}

func encodeCustomJoinedFailed(inputIndex uint32, msg string) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvJoinedFailed)
	pk.W.UnsignedInt(inputIndex)
	if msg != "" {
		pk.W.Bool(true)
		pk.W.String(msg)
	} else {
		pk.W.Bool(false)
	}
	return pk.Finish()
}

func encodeCustomJoinFull(roomID uint32) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvJoinedFull)
	pk.W.UnsignedInt(roomID)
	return pk.Finish()
}

func encodeNewLeader(userID, location uint32) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRevNewLeader)
	pk.W.UnsignedInt(userID)
	pk.W.UnsignedInt(location)
	return pk.Finish()
}

func encodeRemovedFromGroup(reason uint32) *netlib.Packet {
	pk := netlib.New(netlib.CustomGameRecvRemovedFromGroup)
	pk.W.UnsignedInt(reason)
	pk.W.UnsignedInt(0)
	return pk.Finish()
}

func encodeGameServerReady(userID, levelID uint32, token, host string, tcpPort uint32, udpPort uint16, isRejoin bool) *netlib.Packet {
	pk := netlib.New(netlib.GameserverReady)
	pk.W.UnsignedInt(userID)
	pk.W.UnsignedInt(levelID)
	pk.W.String(token)
	pk.W.String(host)
	pk.W.UnsignedInt(tcpPort)
	pk.W.UnsignedShort(udpPort)
	pk.W.Bool(isRejoin)
	return pk.Finish()
}

// --- Client packet handlers ---

// handleCustomGameCreate handles CUSTOM_GAME_CREATE (33),
// sent by LinkUpdater_obj::WriteCustomGameCreate (0x8ba550).
func (m *roomManager) handleCustomGameCreate(u *userConn, r *netlib.Reader) error {
	privacy := r.UnsignedInt()
	playlistID := r.UnsignedInt()
	customGameTypeID := r.UnsignedInt()
	regionOrMax := r.UnsignedInt()
	isPrivateFlag := r.Bool()
	_ = r.Bool() // crossplay / second flag
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	m.leaveRoomLocked(u, true)

	roomID := m.nextID
	m.nextID++
	gs := netlib.DefaultGameSettings()
	if regionOrMax >= 2 && regionOrMax <= 8 {
		gs.MaxPlayers = regionOrMax
	}
	var privByte byte
	if isPrivateFlag {
		privByte = 1
	}
	room := &customRoom{
		ID:               roomID,
		RegionID:         1,
		PlaylistID:       playlistID,
		CustomGameTypeID: customGameTypeID,
		Settings:         gs,
		PrivacyFlags:     privacy,
		PrivacyByte:      privByte,
		LevelSelectMode:  levelSelectVoting,
		LeaderID:         u.brawlhallaID,
		Banned:           make(map[uint32]bool),
		LevelVotes:       make(map[uint32]uint32),
		StruckLevels:     make(map[uint32]bool),
		DoneStriking:     make(map[uint32]bool),
	}
	room.Players = append(room.Players, m.newPlayerSlot(u, 0, 0))
	m.rooms[roomID] = room
	m.userRoom[u.brawlhallaID] = roomID
	pkt := encodeCustomGameJoined(room, false)
	m.mu.Unlock()

	log.Printf("[user %s] created room %d (playlist=%d type=%d)", u.tag, roomID, playlistID, customGameTypeID)
	return u.send(pkt)
}

// handleCustomGameJoin handles CUSTOM_GAME_JOIN (38) and REQUEST_SPECTATE (72),
// sent by LinkUpdater_obj::SendJoinGame (0x8a7730) / SendRequestGame (0x8a7900).
func (m *roomManager) handleCustomGameJoin(u *userConn, r *netlib.Reader, asSpectator bool) error {
	roomID := r.UnsignedInt()
	_ = r.Bool()
	_ = r.Bool()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room, ok := m.rooms[roomID]
	if !ok {
		m.mu.Unlock()
		return u.send(encodeCustomJoinedFailed(0, "Room not found"))
	}
	if room.Banned[u.brawlhallaID] {
		m.mu.Unlock()
		return u.send(encodeCustomJoinedFailed(0, "Banned from room"))
	}
	if !asSpectator && room.totalSlots() >= room.maxPlayers() {
		m.mu.Unlock()
		return u.send(encodeCustomJoinFull(roomID))
	}

	// Remove from any previous room.
	if prevID, inPrev := m.userRoom[u.brawlhallaID]; inPrev && prevID != roomID {
		m.leaveRoomLocked(u, false)
	}

	var announce *netlib.Packet
	if asSpectator {
		if _, idx := room.findSpectator(u.brawlhallaID); idx < 0 {
			baasID := ""
			if u.player != nil {
				baasID = u.player.BaasUserID
			}
			spec := &roomSpectator{
				User:           u,
				UserID:         u.brawlhallaID,
				PlatformID:     platformSwitch,
				Name:           u.playerName(),
				PlatformUserID: baasID,
			}
			room.Spectators = append(room.Spectators, spec)
			pk := netlib.New(netlib.SpectateAnnounceJoin)
			pk.W.UnsignedInt(spec.UserID)
			pk.W.UnsignedInt(spec.PlatformID)
			pk.W.String(spec.Name)
			pk.W.String(spec.PlatformUserID)
			announce = pk.Finish()
		}
	} else {
		if _, idx := room.findPlayer(u.brawlhallaID, 0); idx < 0 {
			slot := m.newPlayerSlot(u, 0, 0)
			room.Players = append(room.Players, slot)
			announce = encodeAnnounceHumanJoin(slot, false)
		}
	}
	m.userRoom[u.brawlhallaID] = roomID
	joinedPkt := encodeCustomGameJoined(room, asSpectator)
	m.mu.Unlock()

	if err := u.send(joinedPkt); err != nil {
		return err
	}
	if announce != nil {
		m.mu.Lock()
		if cur, ok := m.rooms[roomID]; ok {
			cur.broadcast(announce, u.brawlhallaID)
		}
		m.mu.Unlock()
	}
	return nil
}

// handleCustomGameUpdateSettings handles CUSTOM_GAME_UPDATE_SETTINGS (37),
// sent by LinkUpdater_obj::WriteCustomGameUpdateSettings (0x8bae00).
func (m *roomManager) handleCustomGameUpdateSettings(u *userConn, r *netlib.Reader) error {
	playlistID := r.UnsignedInt()
	customGameTypeID := r.UnsignedInt()
	var extraMode uint16
	var gs netlib.GameSettings
	if playlistID == 0 {
		extraMode = r.UnsignedShort()
		gs = netlib.ReadGameSettings(r)
	}
	privacyFlags := r.UnsignedInt()
	privacyByte := r.Byte()
	desc := r.String()
	levelSelectMode := r.UnsignedShort()
	field98 := r.Bool()
	handicapsEnabled := r.Bool()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil || room.LeaderID != u.brawlhallaID {
		m.mu.Unlock()
		return nil
	}
	room.PlaylistID = playlistID
	room.CustomGameTypeID = customGameTypeID
	if playlistID == 0 {
		room.ExtraMode = extraMode
		room.Settings = gs
	}
	room.PrivacyFlags = privacyFlags
	room.PrivacyByte = privacyByte
	room.Description = desc
	room.LevelSelectMode = levelSelectMode
	room.Field98 = field98
	room.HandicapsEnabled = handicapsEnabled
	pkt := encodeCustomGameSettings(room)
	room.broadcast(pkt, 0)
	m.mu.Unlock()
	return nil
}

// handleCustomGameSetCharacter handles CUSTOM_GAME_SET_CHARACTER (41),
// sent by LinkUpdater_obj::WriteCustomGameSetCharacter (0x8ba8a0).
func (m *roomManager) handleCustomGameSetCharacter(u *userConn, r *netlib.Reader) error {
	isBot := r.Bool()
	idx := r.UnsignedInt()
	colorID := r.UnsignedInt()
	isLocked := r.Bool()
	spawnBotID := r.UnsignedInt()
	companionID := r.UnsignedInt()
	emitterGroupID := r.UnsignedInt()
	heroCount := r.UnsignedInt()
	if heroCount > 5 {
		heroCount = 5
	}
	heroes := make([]heroSelection, 0, heroCount)
	for i := uint32(0); i < heroCount; i++ {
		isRand := r.Bool()
		isBase := r.Bool()
		heroID := r.UnsignedInt()
		costumeID := r.UnsignedInt()
		runeIdx := r.UnsignedInt()
		weaponSkins := r.UnsignedInt()
		heroes = append(heroes, heroSelection{
			IsRandom:    isRand,
			IsBaseHero:  isBase,
			HeroID:      heroID,
			CostumeID:   costumeID,
			RuneIndex:   runeIdx,
			WeaponSkins: weaponSkins,
			HeroLevel:   1,
		})
	}
	if r.Err() != nil {
		return r.Err()
	}

	var locked uint32
	if isLocked {
		locked = 1
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if isBot {
		bot, _ := room.findBot(idx)
		if bot != nil && room.LeaderID == u.brawlhallaID {
			bot.ColorID = colorID
			bot.Locked = locked
			bot.SpawnBotID = spawnBotID
			bot.Heroes = heroes
			room.broadcast(encodeCustomRecvBotCharacter(bot, true), 0)
		}
	} else {
		p, _ := room.findPlayer(u.brawlhallaID, idx)
		if p != nil {
			p.ColorID = colorID
			p.Locked = locked
			p.SpawnBotID = spawnBotID
			p.CompanionID = companionID
			p.EmitterGroupID = emitterGroupID
			p.Heroes = heroes
			room.broadcast(encodeCustomRecvCharacter(p, true), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameUnselectChar handles CUSTOM_GAME_UNSELECT_CHAR (43),
// sent by LinkUpdater_obj::WriteCustomGameUnselectChar (0x8bb530).
func (m *roomManager) handleCustomGameUnselectChar(u *userConn, r *netlib.Reader) error {
	isBot := r.Bool()
	idx := r.UnsignedInt()
	flag := r.Bool()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if isBot {
		if bot, _ := room.findBot(idx); bot != nil && room.LeaderID == u.brawlhallaID {
			bot.Locked = 0
			room.broadcast(encodeCustomRecvUnselectChar(true, 0, idx, flag, false), 0)
		}
	} else {
		if p, _ := room.findPlayer(u.brawlhallaID, idx); p != nil {
			p.Locked = 0
			room.broadcast(encodeCustomRecvUnselectChar(false, u.brawlhallaID, idx, flag, false), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameSetTeam handles CUSTOM_GAME_SET_TEAM (42),
// sent by ScreenParty_obj::OptionCallback_OnTeam (0x4a0420).
func (m *roomManager) handleCustomGameSetTeam(u *userConn, r *netlib.Reader) error {
	isBot := r.Bool()
	var targetID, inputIdx, team uint32
	if !isBot {
		targetID = r.UnsignedInt()
		inputIdx = r.UnsignedInt()
		team = r.UnsignedInt()
	} else {
		targetID = r.UnsignedInt() // playerIndex of bot
		team = r.UnsignedInt()
	}
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if isBot {
		if int(targetID) < len(room.Bots) {
			room.Bots[targetID].Team = team
			room.broadcast(encodeCustomRecvTeam(true, targetID, team, 0), 0)
		} else if b, _ := room.findBot(targetID); b != nil {
			b.Team = team
			room.broadcast(encodeCustomRecvTeam(true, targetID, team, 0), 0)
		}
	} else {
		if p, _ := room.findPlayer(targetID, inputIdx); p != nil {
			p.Team = team
			room.broadcast(encodeCustomRecvTeam(false, targetID, team, inputIdx), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameAddGuest handles CUSTOM_GAME_ADD_GUEST (44),
// sent by SendAddGuestToCustomGame (0x8b2710) and SendAddBotToCustomGame (0x8b2850).
func (m *roomManager) handleCustomGameAddGuest(u *userConn, r *netlib.Reader) error {
	isBot := r.Bool()
	arg := r.UnsignedInt() // difficulty for bot, inputIndex for guest
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil || room.totalSlots() >= room.maxPlayers() {
		m.mu.Unlock()
		return nil
	}
	if isBot {
		if room.LeaderID != u.brawlhallaID {
			m.mu.Unlock()
			return nil
		}
		botIdx := uint32(len(room.Bots))
		bot := &roomBot{
			BotIndex:   botIdx,
			Difficulty: arg,
			Team:       0,
			Locked:     1,
			Heroes: []heroSelection{{
				IsRandom:   true,
				IsBaseHero: true,
				HeroID:     3,
				HeroLevel:  1,
			}},
		}
		room.Bots = append(room.Bots, bot)
		room.broadcast(encodeAnnounceBotJoin(bot), 0)
	} else {
		if _, idx := room.findPlayer(u.brawlhallaID, arg); idx < 0 {
			guestCount := uint32(0)
			for _, p := range room.Players {
				if p.UserID == u.brawlhallaID {
					guestCount++
				}
			}
			slot := m.newPlayerSlot(u, guestCount, arg)
			room.Players = append(room.Players, slot)
			room.broadcast(encodeAnnounceHumanJoin(slot, false), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameRemoveGuest handles CUSTOM_GAME_REMOVE_GUEST (45),
// sent by SendRemoveGuestFromCustomGame (0x8b2990).
func (m *roomManager) handleCustomGameRemoveGuest(u *userConn, r *netlib.Reader) error {
	isBot := r.Bool()
	var inputIdx uint32
	if !isBot {
		inputIdx = r.UnsignedInt()
	}
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if isBot {
		if room.LeaderID == u.brawlhallaID && len(room.Bots) > 0 {
			room.Bots = room.Bots[:len(room.Bots)-1]
			room.broadcast(encodeCustomGameLeaveBot(), 0)
		}
	} else {
		if _, idx := room.findPlayer(u.brawlhallaID, inputIdx); idx >= 0 && inputIdx != 0 {
			room.Players = append(room.Players[:idx], room.Players[idx+1:]...)
			room.broadcast(encodeCustomGameLeaveHuman(u.brawlhallaID, inputIdx, false), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameChangeBotDifficulty handles CUSTOM_GAME_CHANGE_BOT_DIFFICULTY (46).
func (m *roomManager) handleCustomGameChangeBotDifficulty(u *userConn, r *netlib.Reader) error {
	botIdx := r.UnsignedInt()
	difficulty := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room != nil && room.LeaderID == u.brawlhallaID {
		if b, _ := room.findBot(botIdx); b != nil {
			b.Difficulty = difficulty
			pk := netlib.New(netlib.CustomGameRecvBotDifficulty)
			pk.W.UnsignedInt(botIdx)
			pk.W.UnsignedInt(difficulty)
			room.broadcast(pk.Finish(), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameChangeHandicaps handles CUSTOM_GAME_CHANGE_HANDICAPS (163),
// sent by SendChangeHandicapSettings (0x8bfc10).
func (m *roomManager) handleCustomGameChangeHandicaps(u *userConn, r *netlib.Reader) error {
	h := netlib.ReadHandicapSettings(r)
	isBot := r.Bool()
	targetID := r.UnsignedInt()
	inputOrLen := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	pk := netlib.New(netlib.CustomGameRecvChangeHandicaps)
	if isBot {
		if b, _ := room.findBot(targetID); b != nil {
			b.Handicap = h
			pk.W.Bool(true)
			pk.W.UnsignedInt(targetID)
			h.WriteTo(&pk.W)
			room.broadcast(pk.Finish(), 0)
		}
	} else {
		if p, _ := room.findPlayer(targetID, inputOrLen); p != nil {
			p.Handicap = h
			pk.W.Bool(false)
			pk.W.UnsignedInt(targetID)
			pk.W.UnsignedInt(inputOrLen)
			h.WriteTo(&pk.W)
			room.broadcast(pk.Finish(), 0)
		}
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameKick handles CUSTOM_GAME_KICK (39).
func (m *roomManager) handleCustomGameKick(u *userConn, r *netlib.Reader) error {
	targetID := r.UnsignedInt()
	_ = r.UnsignedInt() // input index / extra
	if r.Err() != nil {
		return r.Err()
	}
	m.removeMember(u.brawlhallaID, targetID, groupRemovedKicked, false)
	return nil
}

// handleCustomGameBan handles CUSTOM_GAME_BAN (40).
func (m *roomManager) handleCustomGameBan(u *userConn, r *netlib.Reader) error {
	targetID := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}
	m.removeMember(u.brawlhallaID, targetID, groupRemovedBanned, true)
	return nil
}

func (m *roomManager) removeMember(leaderID, targetID, reason uint32, ban bool) {
	m.mu.Lock()
	room := m.roomForUserLocked(leaderID)
	if room == nil || room.LeaderID != leaderID || targetID == leaderID {
		m.mu.Unlock()
		return
	}
	if ban {
		room.Banned[targetID] = true
	}
	var targetConn *userConn
	kept := room.Players[:0]
	for _, p := range room.Players {
		if p.UserID == targetID {
			targetConn = p.User
			room.broadcast(encodeCustomGameLeaveHuman(p.UserID, p.InputIndex, false), targetID)
		} else {
			kept = append(kept, p)
		}
	}
	room.Players = kept
	for i, s := range room.Spectators {
		if s.UserID == targetID {
			targetConn = s.User
			room.Spectators = append(room.Spectators[:i], room.Spectators[i+1:]...)
			break
		}
	}
	delete(m.userRoom, targetID)
	m.mu.Unlock()

	if targetConn != nil {
		_ = targetConn.sendAsync(encodeRemovedFromGroup(reason))
	}
}

// handleCustomGameMakeNewLeader handles CUSTOM_GAME_MAKE_NEW_LEADER (82).
func (m *roomManager) handleCustomGameMakeNewLeader(u *userConn, r *netlib.Reader) error {
	newLeaderID := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room != nil && room.LeaderID == u.brawlhallaID && room.hasUser(newLeaderID) {
		room.LeaderID = newLeaderID
		room.broadcast(encodeNewLeader(newLeaderID, room.RegionID), 0)
	}
	m.mu.Unlock()
	return nil
}

// handleCustomGameDemote handles CUSTOM_GAME_DEMOTE_BRAWLER (81) (empty payload)
// and CUSTOM_GAME_DEMOTE_FORCE (93) (userID, inputIndex).
func (m *roomManager) handleCustomGameDemote(u *userConn, r *netlib.Reader, forced bool) error {
	targetID := u.brawlhallaID
	if forced {
		targetID = r.UnsignedInt()
		_ = r.UnsignedInt()
		if r.Err() != nil {
			return r.Err()
		}
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if forced && room.LeaderID != u.brawlhallaID {
		m.mu.Unlock()
		return nil
	}

	// If the player is the sole human and demotes themselves via Back button,
	// or moves to spectator, notify them cleanly.
	var targetConn *userConn
	var removedSlots []uint32
	kept := room.Players[:0]
	for _, p := range room.Players {
		if p.UserID == targetID {
			targetConn = p.User
			removedSlots = append(removedSlots, p.InputIndex)
		} else {
			kept = append(kept, p)
		}
	}
	room.Players = kept
	if targetConn == nil {
		m.mu.Unlock()
		return nil
	}

	if _, idx := room.findSpectator(targetID); idx < 0 {
		baasID := ""
		if targetConn.player != nil {
			baasID = targetConn.player.BaasUserID
		}
		room.Spectators = append(room.Spectators, &roomSpectator{
			User:           targetConn,
			UserID:         targetID,
			PlatformID:     platformSwitch,
			Name:           targetConn.playerName(),
			PlatformUserID: baasID,
		})
	}
	for _, slotIdx := range removedSlots {
		room.broadcast(encodeCustomGameLeaveHuman(targetID, slotIdx, true), targetID)
	}
	m.mu.Unlock()

	return targetConn.sendAsync(netlib.New(netlib.CustomGameRecvDemoteBrawler).Finish())
}

// handleLeaveSpectateLobby handles LEAVE_SPECTATE_LOBBY (79),
// sent by LinkUpdater_obj::WriteLeaveSpectate (0x8bbec0) when exiting a lobby.
func (m *roomManager) handleLeaveSpectateLobby(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	m.leaveRoomLocked(u, false)
	m.mu.Unlock()

	pk := netlib.New(netlib.RecvLeaveSpectateLobby)
	pk.W.UnsignedInt(u.brawlhallaID)
	pk.W.Bool(false) // false -> client closes custom game & returns to main menu
	return u.send(pk.Finish())
}

// handleCustomGameAskGameList handles CUSTOM_GAME_ASK_GAME_LIST (94),
// returning RECEIVE_ROOMLIST (2480) read by ReadReceiveRoomList (0x8b5b00).
func (m *roomManager) handleCustomGameAskGameList(u *userConn) error {
	m.mu.Lock()
	pk := netlib.New(netlib.ReceiveRoomlist)
	w := &pk.W
	for _, room := range m.rooms {
		if !room.isPublic() {
			continue
		}
		leaderName := ""
		for _, p := range room.Players {
			if p.UserID == room.LeaderID {
				leaderName = p.Name
				break
			}
		}
		w.Bool(true)
		w.UnsignedInt(room.ID)
		w.UnsignedInt(0)
		w.UnsignedInt(room.RegionID)
		w.UnsignedInt(uint32(room.totalSlots()))
		w.String(leaderName)
		w.String(room.Description)
		w.UnsignedInt(room.PrivacyFlags)
		w.String("")
		w.UnsignedInt(platformSwitch)
		w.UnsignedInt(0)
		w.UnsignedInt(0)
		w.Bool(false) // hasPassword
		w.UnsignedShort(room.LevelSelectMode)
		room.Settings.WriteTo(w)
		w.Bool(false) // friend/platform list 1
		w.Bool(false) // list 2
		w.Bool(room.HandicapsEnabled)
	}
	w.Bool(false)
	m.mu.Unlock()
	return u.send(pk.Finish())
}

// handleCustomGameExitScoreboard handles CUSTOM_GAME_EXIT_SCOREBOARD (85).
func (m *roomManager) handleCustomGameExitScoreboard(u *userConn) error {
	return u.send(netlib.New(netlib.CustomGameExitScoreboardResponse).Finish())
}

// --- Level Select handlers ---

// handleEnterLevelSelect handles ENTER_LEVEL_SELECT (55),
// sent by CustomGameData_obj::StartMatchPreLevelSelect (0xb73390).
func (m *roomManager) handleEnterLevelSelect(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil || room.LeaderID != u.brawlhallaID {
		m.mu.Unlock()
		pk := netlib.New(netlib.CustomGameRecvEnterLevelSelect)
		pk.W.Bool(false)
		return u.send(pk.Finish())
	}

	// If Random map mode, skip level select screen and launch match immediately.
	if room.LevelSelectMode == levelSelectRandom {
		room.ChosenLevelID = defaultLevelID
		launch := m.prepareMatchLocked(room)
		m.mu.Unlock()
		m.dispatchMatchLaunch(launch)
		return nil
	}

	room.InLevelSelect = true
	room.LevelVotes = make(map[uint32]uint32)
	room.StruckLevels = make(map[uint32]bool)
	room.DoneStriking = make(map[uint32]bool)

	pk := netlib.New(netlib.CustomGameRecvEnterLevelSelect)
	pk.W.Bool(true)
	writeGroupHeroData(&pk.W, room)
	room.broadcast(pk.Finish(), 0)
	m.mu.Unlock()
	return nil
}

// handleExitLevelSelect handles EXIT_LEVEL_SELECT (56),
// sent by ScreenLevelSelect_obj::OnClose (0x54fc00).
func (m *roomManager) handleExitLevelSelect(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room != nil && room.InLevelSelect {
		room.InLevelSelect = false
		room.broadcast(netlib.New(netlib.RecvLeaveLevelSelect).Finish(), 0)
	}
	m.mu.Unlock()
	return nil
}

// handleLevelSelectChoice handles LEVEL_SELECT_CHOICE (57),
// sent by LinkUpdater_obj::WriteLevelSelectChoice (0x8bb870).
func (m *roomManager) handleLevelSelectChoice(u *userConn, r *netlib.Reader) error {
	inputIdx := r.UnsignedInt()
	levelID := r.UnsignedInt()
	isStrike := r.Bool()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil || !room.InLevelSelect {
		m.mu.Unlock()
		return nil
	}

	pk := netlib.New(netlib.CustomGameRecvChoiceLevelSelect)
	pk.W.Bool(isStrike)
	pk.W.UnsignedInt(u.brawlhallaID)
	pk.W.UnsignedInt(inputIdx)
	pk.W.UnsignedInt(levelID)
	pk.W.Bool(false)
	pk.W.UnsignedShort(0)
	pk.W.Bool(false)
	room.broadcast(pk.Finish(), 0)

	key := u.brawlhallaID<<8 | (inputIdx & 0xff)
	var launch *matchLaunch
	if isStrike {
		room.StruckLevels[levelID] = true
	} else {
		room.LevelVotes[key] = levelID
		if len(room.LevelVotes) >= len(room.Players) {
			winnerLevel := levelID
			if winnerLevel == 0 {
				winnerLevel = defaultLevelID
			}
			room.ChosenLevelID = winnerLevel
			room.InLevelSelect = false

			win := netlib.New(netlib.RecvWinnerLevelSelect)
			win.W.UnsignedInt(winnerLevel)
			win.W.UnsignedInt(u.brawlhallaID)
			win.W.UnsignedInt(inputIdx)
			room.broadcast(win.Finish(), 0)

			launch = m.prepareMatchLocked(room)
		}
	}
	m.mu.Unlock()

	if launch != nil {
		m.dispatchMatchLaunch(launch)
	}
	return nil
}

// handleLevelSelectDoneStriking handles LEVEL_SELECT_DONE_STRIKING (58),
// sent by ScreenLevelSelect_obj::OnEndStriking (0x5527c0).
func (m *roomManager) handleLevelSelectDoneStriking(u *userConn, r *netlib.Reader) error {
	inputIdx := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}

	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil || !room.InLevelSelect {
		m.mu.Unlock()
		return nil
	}
	key := u.brawlhallaID<<8 | (inputIdx & 0xff)
	room.DoneStriking[key] = true

	pk := netlib.New(netlib.RecvLevelSelectDoneStriking)
	pk.W.UnsignedInt(u.brawlhallaID)
	pk.W.UnsignedInt(inputIdx)
	room.broadcast(pk.Finish(), 0)

	var launch *matchLaunch
	if len(room.DoneStriking) >= len(room.Players) {
		winnerLevel := defaultLevelID
		for cand := uint32(1); cand <= 32; cand++ {
			if !room.StruckLevels[cand] {
				winnerLevel = cand
				break
			}
		}
		room.ChosenLevelID = winnerLevel
		room.InLevelSelect = false

		win := netlib.New(netlib.RecvWinnerLevelSelect)
		win.W.UnsignedInt(winnerLevel)
		win.W.UnsignedInt(u.brawlhallaID)
		win.W.UnsignedInt(inputIdx)
		room.broadcast(win.Finish(), 0)

		launch = m.prepareMatchLocked(room)
	}
	m.mu.Unlock()

	if launch != nil {
		m.dispatchMatchLaunch(launch)
	}
	return nil
}

// --- Matchmaking handlers ---

// handleMatchmakingJoin handles MATCHMAKING_JOIN (31),
// sent by CustomGameData_obj::EnterQueue (0xb73740).
func (m *roomManager) handleMatchmakingJoin(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		// Create an implicit 1-player matchmaking party if client queued directly.
		roomID := m.nextID
		m.nextID++
		room = &customRoom{
			ID:           roomID,
			RegionID:     1,
			PlaylistID:   1,
			Settings:     netlib.DefaultGameSettings(),
			LeaderID:     u.brawlhallaID,
			Banned:       make(map[uint32]bool),
			LevelVotes:   make(map[uint32]uint32),
			StruckLevels: make(map[uint32]bool),
			DoneStriking: make(map[uint32]bool),
		}
		room.Players = append(room.Players, m.newPlayerSlot(u, 0, 0))
		m.rooms[roomID] = room
		m.userRoom[u.brawlhallaID] = roomID
	}
	if room.InQueue {
		m.mu.Unlock()
		return nil
	}

	room.InQueue = true
	playlist := room.PlaylistID
	if playlist == 0 {
		playlist = 1
	}
	m.queues[playlist] = append(m.queues[playlist], room.ID)

	// Acknowledge queue entry to all room members.
	joinAck := netlib.New(netlib.MatchmakingRecvJoin)
	joinAck.W.Bool(true)
	writeGroupHeroData(&joinAck.W, room)
	room.broadcast(joinAck.Finish(), 0)

	announce := netlib.New(netlib.MatchmakingAnnouncePlayers)
	announce.W.Bool(true)
	announce.W.Bool(false)
	room.broadcast(announce.Finish(), 0)

	// Pair two waiting rooms on the same playlist into a match immediately.
	var launch *matchLaunch
	if q := m.queues[playlist]; len(q) >= 2 {
		r1 := m.rooms[q[0]]
		r2 := m.rooms[q[1]]
		m.queues[playlist] = q[2:]
		if r1 != nil && r2 != nil {
			r1.InQueue = false
			r2.InQueue = false
			launch = m.prepareMatchmakePairLocked(playlist, r1, r2)
		}
	}
	m.mu.Unlock()

	if launch != nil {
		m.dispatchMatchLaunch(launch)
	}
	return nil
}

// handleMatchmakingLeave handles MATCHMAKING_LEAVE (32),
// sent by CustomGameData_obj::LeaveQueue (0xb793f0).
func (m *roomManager) handleMatchmakingLeave(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room != nil && room.InQueue {
		m.dequeueRoomLocked(room)
		pk := netlib.New(netlib.MatchmakingReceiveLeaveQueue)
		pk.W.Bool(false)
		room.broadcast(pk.Finish(), 0)
	}
	m.mu.Unlock()
	return nil
}

// handleMatchmakingForceStart handles MATCHMAKING_FORCE_START (48),
// launching a queued room immediately (with an AI opponent if solo).
func (m *roomManager) handleMatchmakingForceStart(u *userConn) error {
	m.mu.Lock()
	room := m.roomForUserLocked(u.brawlhallaID)
	if room == nil {
		m.mu.Unlock()
		return nil
	}
	if room.InQueue {
		m.dequeueRoomLocked(room)
	}
	room.ChosenLevelID = defaultLevelID
	launch := m.prepareMatchLocked(room)
	m.mu.Unlock()
	m.dispatchMatchLaunch(launch)
	return nil
}

func (m *roomManager) dequeueRoomLocked(room *customRoom) {
	room.InQueue = false
	for pl, q := range m.queues {
		for i, id := range q {
			if id == room.ID {
				m.queues[pl] = append(q[:i], q[i+1:]...)
				break
			}
		}
	}
}

// onDisconnect removes a user from any active room or matchmaking queue.
func (m *roomManager) onDisconnect(u *userConn) {
	if u.brawlhallaID == 0 {
		return
	}
	m.mu.Lock()
	m.leaveRoomLocked(u, false)
	m.mu.Unlock()
}

func (m *roomManager) roomForUserLocked(userID uint32) *customRoom {
	id, ok := m.userRoom[userID]
	if !ok {
		return nil
	}
	return m.rooms[id]
}

func (m *roomManager) leaveRoomLocked(u *userConn, silent bool) {
	roomID, ok := m.userRoom[u.brawlhallaID]
	if !ok {
		return
	}
	delete(m.userRoom, u.brawlhallaID)
	room, ok := m.rooms[roomID]
	if !ok {
		return
	}

	var leftSlots []uint32
	kept := room.Players[:0]
	for _, p := range room.Players {
		if p.UserID == u.brawlhallaID {
			leftSlots = append(leftSlots, p.InputIndex)
		} else {
			kept = append(kept, p)
		}
	}
	room.Players = kept

	var leftSpec bool
	keptSpecs := room.Spectators[:0]
	for _, s := range room.Spectators {
		if s.UserID == u.brawlhallaID {
			leftSpec = true
		} else {
			keptSpecs = append(keptSpecs, s)
		}
	}
	room.Spectators = keptSpecs

	if len(room.Players) == 0 && len(room.Spectators) == 0 {
		if room.InQueue {
			m.dequeueRoomLocked(room)
		}
		delete(m.rooms, roomID)
		return
	}

	for _, slot := range leftSlots {
		room.broadcast(encodeCustomGameLeaveHuman(u.brawlhallaID, slot, silent), u.brawlhallaID)
	}
	if leftSpec {
		pk := netlib.New(netlib.RecvLeaveSpectateLobby)
		pk.W.UnsignedInt(u.brawlhallaID)
		pk.W.Bool(false)
		room.broadcast(pk.Finish(), u.brawlhallaID)
	}

	if room.LeaderID == u.brawlhallaID {
		if len(room.Players) > 0 {
			room.LeaderID = room.Players[0].UserID
		} else if len(room.Spectators) > 0 {
			room.LeaderID = room.Spectators[0].UserID
		}
		room.broadcast(encodeNewLeader(room.LeaderID, room.RegionID), 0)
	}
}

// --- Match launch coordination ---

type matchLaunch struct {
	session      *matchSession
	levelID      uint32
	participants []*userConn
	sendCountdown bool
}

func (m *roomManager) prepareMatchLocked(room *customRoom) *matchLaunch {
	if m.gs == nil {
		return nil
	}
	levelID := room.ChosenLevelID
	if levelID == 0 {
		levelID = defaultLevelID
	}
	onlineMode := uint32(4) // custom
	if room.PlaylistID != 0 {
		onlineMode = 1 // matchmaking
	}
	spec := matchSpec{
		LevelID:          levelID,
		OnlineMode:       onlineMode,
		PlaylistID:       room.PlaylistID,
		HeroesPerPlayer:  room.heroesPerPlayer(),
		HasHandicaps:     room.HandicapsEnabled,
		Settings:         room.Settings,
		Players:          cloneRoomPlayers(room.Players),
		Bots:             cloneRoomBots(room.Bots),
	}
	sess := m.gs.createSession(spec)
	return &matchLaunch{
		session:      sess,
		levelID:      levelID,
		participants: room.uniqueUsers(),
	}
}

func (m *roomManager) prepareMatchmakePairLocked(playlist uint32, r1, r2 *customRoom) *matchLaunch {
	if m.gs == nil {
		return nil
	}
	players := append(cloneRoomPlayers(r1.Players), cloneRoomPlayers(r2.Players)...)
	bots := append(cloneRoomBots(r1.Bots), cloneRoomBots(r2.Bots)...)
	settings := netlib.DefaultGameSettings()
	settings.MaxPlayers = uint32(len(players) + len(bots))
	if settings.MaxPlayers < 2 {
		settings.MaxPlayers = 2
	}
	spec := matchSpec{
		LevelID:         defaultLevelID,
		OnlineMode:      1, // matchmaking
		PlaylistID:      playlist,
		HeroesPerPlayer: 1,
		Settings:        settings,
		Players:         players,
		Bots:            bots,
	}
	sess := m.gs.createSession(spec)
	users := append(r1.uniqueUsers(), r2.uniqueUsers()...)
	return &matchLaunch{
		session:       sess,
		levelID:       defaultLevelID,
		participants:  users,
		sendCountdown: true,
	}
}

func (m *roomManager) dispatchMatchLaunch(l *matchLaunch) {
	if l == nil || l.session == nil || m.gs == nil {
		return
	}
	host, tcpPort, udpPort := m.gs.advertiseAddr()
	for _, u := range l.participants {
		if l.sendCountdown {
			cd := netlib.New(netlib.CountdownStart)
			cd.W.UnsignedInt(1)
			cd.W.String("")
			_ = u.sendAsync(cd.Finish())
		}
		tok := l.session.tokenForUser(u.brawlhallaID)
		if tok == "" {
			continue
		}
		ready := encodeGameServerReady(u.brawlhallaID, l.levelID, tok, host, tcpPort, udpPort, false)
		if err := u.sendAsync(ready); err != nil {
			log.Printf("[match %d] GAMESERVER_READY to %s: %s", l.session.matchID, u.tag, redact.Err(err))
		}
	}
}

func cloneRoomPlayers(in []*roomPlayer) []roomPlayer {
	out := make([]roomPlayer, len(in))
	for i, p := range in {
		cp := *p
		cp.User = nil
		cp.Heroes = append([]heroSelection(nil), p.Heroes...)
		out[i] = cp
	}
	return out
}

func cloneRoomBots(in []*roomBot) []roomBot {
	out := make([]roomBot, len(in))
	for i, b := range in {
		cp := *b
		cp.Heroes = append([]heroSelection(nil), b.Heroes...)
		out[i] = cp
	}
	return out
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
