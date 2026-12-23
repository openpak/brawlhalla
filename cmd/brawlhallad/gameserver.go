package main

// Embedded Brawlhalla game server (TCP + UDP input relay).
//
// Once the user server sends GAMESERVER_READY (2434), each client opens a TCP
// connection (ConnectionPtr) and a UDP socket (UDPConnection) to the game
// server, authenticates over TCP with GAMESERVER_LOGIN (10400), receives a
// personalized WELCOME (10310) containing the match seed, UDP secret key,
// GameSettings and full PlayerData roster, signals readiness with
// ENT_READY_TO_START (10409), receives GAME_TIMER (10313) to begin online play,
// and exchanges deterministic rollback inputs via PLAYER_INPUT (10407) /
// PLAYER_INPUT_BUNDLE (10309) over UDP (with TCP_INDEXED_PACKET 10316 / plain
// TCP fallback).

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"openpak/brawlhalla/netlib"
	"openpak/brawlhalla/redact"
)

type matchSpec struct {
	LevelID         uint32
	OnlineMode      uint32 // 1 = matchmaking, 4 = custom
	PlaylistID      uint32
	HeroesPerPlayer uint32
	HasHandicaps    bool
	Settings        netlib.GameSettings
	Players         []roomPlayer
	Bots            []roomBot
}

type matchEntity struct {
	EntID     uint32 // 1-based entity ID (fits in 4 bits: 1..15)
	IsBot     bool
	IsGuest   bool
	Player    roomPlayer
	Bot       roomBot
}

type inputEntry struct {
	EntID      uint8
	Timestamp  uint32
	InputState uint16 // 14-bit bitmask
}

type matchParticipant struct {
	UserID    uint32
	AuthToken string
	SecretKey uint16
	EntIDs    []uint32

	mu               sync.Mutex
	tcpConn          net.Conn
	tcpWriter        *bufio.Writer
	udpAddr          *net.UDPAddr
	loggedIn         bool
	ready            bool
	disconnected     bool
	lastClientUDPIdx uint16
	lastClientTCPIdx uint16
	nextServerUDPIdx uint16
}

func (p *matchParticipant) sendTCP(pkt *netlib.Packet) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tcpWriter == nil {
		return io.ErrClosedPipe
	}
	raw, err := pkt.Encode()
	if err != nil {
		return err
	}
	if _, err := p.tcpWriter.Write(raw); err != nil {
		return err
	}
	return p.tcpWriter.Flush()
}

type matchSession struct {
	matchID uint32
	seed    uint32
	spec    matchSpec

	mu           sync.Mutex
	entities     []matchEntity
	participants map[uint32]*matchParticipant // userID -> participant
	started      bool
	startTime    time.Time
	winReported  bool
	inputs       []inputEntry
}

func (s *matchSession) tokenForUser(userID uint32) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.participants[userID]; ok {
		return p.AuthToken
	}
	return ""
}

func (s *matchSession) serverTimeMS() uint32 {
	if !s.started {
		return 0
	}
	d := time.Since(s.startTime).Milliseconds()
	if d < 0 {
		return 0
	}
	return uint32(d)
}

type gameServer struct {
	advHost    string
	advTCPPort uint32
	advUDPPort uint16

	nextMatchID atomic.Uint32

	mu         sync.Mutex
	byToken    map[string]*matchSession // authToken -> session
	byUser     map[uint32]*matchSession // userID -> active session
	udpConn    *net.UDPConn
}

func newGameServer(advHost string, advTCPPort uint32, advUDPPort uint16) *gameServer {
	return &gameServer{
		advHost:    advHost,
		advTCPPort: advTCPPort,
		advUDPPort: advUDPPort,
		byToken:    make(map[string]*matchSession),
		byUser:     make(map[uint32]*matchSession),
	}
}

func (gs *gameServer) setAdvertiseAddr(host string, tcpPort uint32, udpPort uint16) {
	gs.mu.Lock()
	gs.advHost = host
	gs.advTCPPort = tcpPort
	gs.advUDPPort = udpPort
	gs.mu.Unlock()
}

func (gs *gameServer) advertiseAddr() (string, uint32, uint16) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	return gs.advHost, gs.advTCPPort, gs.advUDPPort
}

func (gs *gameServer) createSession(spec matchSpec) *matchSession {
	if spec.HeroesPerPlayer == 0 {
		spec.HeroesPerPlayer = 1
	}
	var seedBytes [4]byte
	_, _ = rand.Read(seedBytes[:])
	seed := binary.BigEndian.Uint32(seedBytes[:])
	if seed == 0 {
		seed = 1
	}

	sess := &matchSession{
		matchID:      gs.nextMatchID.Add(1),
		seed:         seed,
		spec:         spec,
		participants: make(map[uint32]*matchParticipant),
	}

	var entID uint32 = 1
	for _, pl := range spec.Players {
		part, ok := sess.participants[pl.UserID]
		if !ok {
			var keyBytes [2]byte
			_, _ = rand.Read(keyBytes[:])
			secKey := binary.BigEndian.Uint16(keyBytes[:])
			if secKey == 0 {
				secKey = 1
			}
			part = &matchParticipant{
				UserID:    pl.UserID,
				AuthToken: randomHex(16),
				SecretKey: secKey,
			}
			sess.participants[pl.UserID] = part
		}
		part.EntIDs = append(part.EntIDs, entID)
		sess.entities = append(sess.entities, matchEntity{
			EntID:   entID,
			IsBot:   false,
			IsGuest: pl.GuestIndex != 0,
			Player:  pl,
		})
		entID++
	}

	for _, b := range spec.Bots {
		sess.entities = append(sess.entities, matchEntity{
			EntID: entID,
			IsBot: true,
			Bot:   b,
		})
		entID++
	}

	gs.mu.Lock()
	for uid, part := range sess.participants {
		gs.byToken[part.AuthToken] = sess
		gs.byUser[uid] = sess
	}
	gs.mu.Unlock()
	return sess
}

// serveTCP handles one client's TCP connection to the game server.
func (gs *gameServer) serveTCP(c net.Conn) {
	defer c.Close()
	tag := redact.Tag(c.RemoteAddr().String())
	r := bufio.NewReader(c)
	w := bufio.NewWriter(c)

	var sess *matchSession
	var part *matchParticipant

	defer func() {
		if sess != nil && part != nil {
			gs.handleParticipantDisconnect(sess, part, c)
		}
	}()

	for {
		c.SetReadDeadline(time.Now().Add(2 * time.Minute))
		pkt, err := netlib.ReadPacket(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("[game-tcp %s] read: %s", tag, redact.Err(err))
			}
			return
		}

		if part == nil {
			if pkt.Type != netlib.GameserverLogin && pkt.Type != netlib.GameserverLoginRejoin {
				log.Printf("[game-tcp %s] expected login, got packet %d", tag, pkt.Type)
				return
			}
			var loginErr error
			sess, part, loginErr = gs.handleLogin(c, w, pkt)
			if loginErr != nil {
				log.Printf("[game-tcp %s] login failed: %s", tag, redact.Err(loginErr))
				return
			}
			continue
		}

		if err := gs.handleGamePacket(sess, part, pkt, false); err != nil {
			log.Printf("[game-tcp %s] packet %d: %s", tag, pkt.Type, redact.Err(err))
			return
		}
	}
}

// serveUDP runs the game server UDP receive loop until conn is closed.
func (gs *gameServer) serveUDP(conn *net.UDPConn) {
	gs.mu.Lock()
	gs.udpConn = conn
	gs.mu.Unlock()

	buf := make([]byte, 4096)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("[game-udp] read: %s", redact.Err(err))
			continue
		}
		d, err := netlib.DecodeUDPClientDatagram(buf[:n])
		if err != nil {
			continue
		}
		gs.handleUDPDatagram(addr, d)
	}
}

func (gs *gameServer) handleUDPDatagram(addr *net.UDPAddr, d *netlib.UDPClientDatagram) {
	gs.mu.Lock()
	sess := gs.byUser[d.UserID]
	gs.mu.Unlock()
	if sess == nil {
		return
	}
	sess.mu.Lock()
	part := sess.participants[d.UserID]
	sess.mu.Unlock()
	if part == nil || part.SecretKey != d.SecretKey {
		return
	}

	part.mu.Lock()
	part.udpAddr = addr
	part.mu.Unlock()

	if !d.IsIndexed {
		for _, pkt := range d.Packets {
			if pkt.Type == netlib.LastUdpIndexRecv {
				// Client ACK of server-indexed UDP packets.
				continue
			}
			_ = gs.handleGamePacket(sess, part, pkt, true)
		}
		return
	}

	// Indexed batch: process any unseen packets in sequence order and ACK.
	var highest uint16
	var updated bool
	for i, pkt := range d.Packets {
		idx := d.FirstIndex + uint16(i)
		part.mu.Lock()
		isNew := seqGreater16(idx, part.lastClientUDPIdx)
		if isNew {
			part.lastClientUDPIdx = idx
			highest = idx
			updated = true
		}
		part.mu.Unlock()
		if isNew {
			_ = gs.handleGamePacket(sess, part, pkt, true)
		}
	}
	if updated {
		gs.sendUDPAck(part, highest)
	}
}

func (gs *gameServer) sendUDPAck(part *matchParticipant, lastIdx uint16) {
	ack := netlib.New(netlib.LastUdpIndexRecv)
	ack.W.UnsignedShort(lastIdx)
	d := &netlib.UDPServerDatagram{
		IsIndexed: false,
		Packets:   []*netlib.Packet{ack.Finish()},
	}
	raw, err := d.Encode()
	if err != nil {
		return
	}
	gs.mu.Lock()
	uc := gs.udpConn
	gs.mu.Unlock()
	part.mu.Lock()
	addr := part.udpAddr
	part.mu.Unlock()
	if uc != nil && addr != nil {
		_, _ = uc.WriteToUDP(raw, addr)
	}
}

func (gs *gameServer) sendToParticipant(part *matchParticipant, pkt *netlib.Packet, preferUDP bool) {
	if preferUDP {
		gs.mu.Lock()
		uc := gs.udpConn
		gs.mu.Unlock()
		part.mu.Lock()
		addr := part.udpAddr
		part.mu.Unlock()
		if uc != nil && addr != nil {
			d := &netlib.UDPServerDatagram{
				IsIndexed: false,
				Packets:   []*netlib.Packet{pkt},
			}
			if raw, err := d.Encode(); err == nil {
				if _, err := uc.WriteToUDP(raw, addr); err == nil {
					return
				}
			}
		}
	}
	_ = part.sendTCP(pkt)
}

func (gs *gameServer) handleLogin(c net.Conn, w *bufio.Writer, pkt *netlib.Packet) (*matchSession, *matchParticipant, error) {
	r := netlib.NewReader(pkt.Payload)
	userID := r.UnsignedInt()
	token := r.String()
	if r.Err() != nil {
		return nil, nil, r.Err()
	}

	gs.mu.Lock()
	sess := gs.byToken[token]
	gs.mu.Unlock()
	if sess == nil {
		if pkt.Type == netlib.GameserverLoginRejoin {
			fail := netlib.New(netlib.RejoinFailed)
			fail.W.Bool(true)
			if raw, err := fail.Finish().Encode(); err == nil {
				_, _ = w.Write(raw)
				_ = w.Flush()
			}
		}
		return nil, nil, fmt.Errorf("unknown match token")
	}

	sess.mu.Lock()
	part := sess.participants[userID]
	if part == nil || part.AuthToken != token {
		sess.mu.Unlock()
		return nil, nil, fmt.Errorf("user %d does not match token", userID)
	}
	wasDisconnected := part.disconnected
	part.mu.Lock()
	part.tcpConn = c
	part.tcpWriter = w
	part.loggedIn = true
	part.disconnected = false
	part.mu.Unlock()

	welcome := encodeWelcome(sess, userID, pkt.Type == netlib.GameserverLoginRejoin)
	sess.mu.Unlock()

	if err := part.sendTCP(welcome); err != nil {
		return nil, nil, err
	}

	if wasDisconnected {
		sess.mu.Lock()
		for _, eid := range part.EntIDs {
			reconn := netlib.New(netlib.EntReconnected)
			reconn.W.UnsignedInt(eid)
			rp := reconn.Finish()
			for uid, other := range sess.participants {
				if uid != userID {
					_ = other.sendTCP(rp)
				}
			}
		}
		sess.mu.Unlock()
	}
	return sess, part, nil
}

func (gs *gameServer) handleGamePacket(sess *matchSession, part *matchParticipant, pkt *netlib.Packet, viaUDP bool) error {
	switch pkt.Type {
	case netlib.TcpIndexedPacket:
		frame, err := netlib.DecodeTCPIndexedPayload(pkt.Payload)
		if err != nil {
			return err
		}
		for i, inner := range frame.Packets {
			idx := frame.FirstIndex + uint16(i)
			part.mu.Lock()
			isNew := seqGreater16(idx, part.lastClientTCPIdx)
			if isNew {
				part.lastClientTCPIdx = idx
			}
			part.mu.Unlock()
			if isNew {
				if err := gs.handleGamePacket(sess, part, inner, false); err != nil {
					return err
				}
			}
		}
		return nil

	case netlib.EntReadyToStart:
		sess.mu.Lock()
		part.mu.Lock()
		part.ready = true
		part.mu.Unlock()
		allReady := true
		for _, p := range sess.participants {
			p.mu.Lock()
			ok := p.ready
			p.mu.Unlock()
			if !ok {
				allReady = false
				break
			}
		}
		var startPkt *netlib.Packet
		var targets []*matchParticipant
		if allReady && !sess.started {
			sess.started = true
			sess.startTime = time.Now()
			gt := netlib.New(netlib.GameTimer)
			gt.W.Bool(true) // startOnlinePlay
			gt.W.UnsignedInt(0)
			startPkt = gt.Finish()
			for _, p := range sess.participants {
				targets = append(targets, p)
			}
		} else if sess.started {
			gt := netlib.New(netlib.GameTimer)
			gt.W.Bool(true)
			gt.W.UnsignedInt(sess.serverTimeMS())
			startPkt = gt.Finish()
			targets = []*matchParticipant{part}
		}
		sess.mu.Unlock()
		if startPkt != nil {
			for _, t := range targets {
				_ = t.sendTCP(startPkt)
			}
		}
		return nil

	case netlib.PlayerInput:
		r := netlib.NewReader(pkt.Payload)
		entID := uint8(r.ReadBits(4))
		ts := r.UnsignedInt()
		state := uint16(r.ReadBits(14))
		if r.Err() != nil {
			return r.Err()
		}
		entry := inputEntry{EntID: entID, Timestamp: ts, InputState: state}

		sess.mu.Lock()
		sess.inputs = append(sess.inputs, entry)
		srvTime := sess.serverTimeMS()
		others := make([]*matchParticipant, 0, len(sess.participants))
		for uid, other := range sess.participants {
			if uid != part.UserID {
				others = append(others, other)
			}
		}
		sess.mu.Unlock()

		bundle := encodePlayerInputBundle(srvTime, []inputEntry{entry})
		for _, other := range others {
			gs.sendToParticipant(other, bundle, true)
		}
		return nil

	case netlib.PlayerInputNoOp:
		r := netlib.NewReader(pkt.Payload)
		clientTime := r.UnsignedInt()
		seq := r.UnsignedInt()
		if r.Err() != nil {
			return r.Err()
		}
		pong := netlib.New(netlib.PlayerInputNoOp)
		pong.W.UnsignedInt(clientTime)
		pong.W.UnsignedInt(seq)
		gs.sendToParticipant(part, pong.Finish(), viaUDP)
		return nil

	case netlib.ClientToServerWinState:
		return gs.handleWinState(sess, pkt.Payload)

	case netlib.ExitGameserver:
		lobby := netlib.New(netlib.SendUserLobby)
		lobby.W.Bool(false) // return to custom lobby rather than closing it
		lobby.W.String("")
		_ = part.sendTCP(lobby.Finish())
		return io.EOF

	case netlib.ResynchReady, netlib.StartRejoin, netlib.AnnounceSuddenDeath,
		netlib.EntPowerCast, netlib.EntPowerHit, netlib.ItemPickup, netlib.ItemThrow,
		netlib.WriteKillUpdate, netlib.UserFinishMap, netlib.ClientQuestEvent,
		netlib.TagInOrOut, netlib.ItemSpawn, netlib.EntPowerDodged,
		netlib.EntUpdateRelayIndex, netlib.EntSpawnLand, netlib.WaveStart:
		// Deterministic simulation telemetry / events; no mandatory reply.
		return nil
	}
	return nil
}

// handleWinState reads CLIENT_TO_SERVER_WIN_STATE (10402) from WriteWinState (0x8a32f0)
// and broadcasts GAME_TO_CLIENT_MAP_WIN_STATE (10312) for ReadWinState (0x8a6730).
func (gs *gameServer) handleWinState(sess *matchSession, payload []byte) error {
	r := netlib.NewReader(payload)
	_ = r.UnsignedInt() // time
	_ = r.Bool()        // finished
	_ = r.UnsignedInt() // syncVal
	_ = netlib.ReadGameSettings(r)

	type placing struct {
		entID  uint32
		score  uint32
		lives  uint32
		damage float32
	}
	var placings []placing
	for r.Bool() {
		placings = append(placings, placing{
			entID:  r.UnsignedInt(),
			score:  r.UnsignedInt(),
			lives:  r.UnsignedInt(),
			damage: r.Float(),
		})
	}
	if r.Err() != nil {
		return r.Err()
	}

	sess.mu.Lock()
	if sess.winReported {
		sess.mu.Unlock()
		return nil
	}
	sess.winReported = true

	entByID := make(map[uint32]matchEntity, len(sess.entities))
	for _, e := range sess.entities {
		entByID[e.EntID] = e
	}

	pk := netlib.New(netlib.GameToClientMapWinState)
	w := &pk.W
	for i, pl := range placings {
		w.Bool(true)
		ent := entByID[pl.entID]
		var uid uint32
		var name, clan string
		var disc bool
		if !ent.IsBot {
			uid = ent.Player.UserID
			name = ent.Player.Name
			clan = ent.Player.ClanName
			if part, ok := sess.participants[uid]; ok {
				part.mu.Lock()
				disc = part.disconnected
				part.mu.Unlock()
			}
		} else {
			name = "Bot"
		}
		w.UnsignedInt(pl.entID)
		w.UnsignedInt(uid)
		w.String(name)
		w.String(clan)
		w.UnsignedShort(uint16(i + 1)) // place (1-based)
		w.UnsignedInt(pl.score)
		w.UnsignedShort(uint16(pl.lives))
		w.Bool(disc)
	}
	w.Bool(false)
	winPkt := pk.Finish()

	targets := make([]*matchParticipant, 0, len(sess.participants))
	for _, p := range sess.participants {
		targets = append(targets, p)
	}
	sess.mu.Unlock()

	for _, t := range targets {
		_ = t.sendTCP(winPkt)
	}
	return nil
}

func (gs *gameServer) handleParticipantDisconnect(sess *matchSession, part *matchParticipant, c net.Conn) {
	part.mu.Lock()
	if part.tcpConn != c {
		part.mu.Unlock()
		return
	}
	part.tcpConn = nil
	part.tcpWriter = nil
	part.disconnected = true
	part.mu.Unlock()

	sess.mu.Lock()
	srvTime := sess.serverTimeMS()
	active := 0
	for uid, other := range sess.participants {
		other.mu.Lock()
		isUp := other.tcpConn != nil
		other.mu.Unlock()
		if isUp {
			active++
			if uid != part.UserID {
				for _, eid := range part.EntIDs {
					dp := netlib.New(netlib.EntDisconnected)
					dp.W.UnsignedInt(eid)
					dp.W.UnsignedInt(srvTime)
					_ = other.sendTCP(dp.Finish())
				}
			}
		}
	}
	tokens := make([]string, 0, len(sess.participants))
	uids := make([]uint32, 0, len(sess.participants))
	if active == 0 {
		for uid, p := range sess.participants {
			tokens = append(tokens, p.AuthToken)
			uids = append(uids, uid)
		}
	}
	sess.mu.Unlock()

	if active == 0 {
		gs.mu.Lock()
		for _, tok := range tokens {
			delete(gs.byToken, tok)
		}
		for _, uid := range uids {
			if gs.byUser[uid] == sess {
				delete(gs.byUser, uid)
			}
		}
		gs.mu.Unlock()
	}
}

// encodeWelcome builds WELCOME (10310) or WELCOME_REJOIN (10306),
// read by Game_obj::ReadWelcome (0xa82ef0).
// The packet is personalized per recipient so their own human entity has isLocal=true.
func encodeWelcome(sess *matchSession, recipientUserID uint32, rejoin bool) *netlib.Packet {
	pktType := netlib.Welcome
	if rejoin {
		pktType = netlib.WelcomeRejoin
	}
	pk := netlib.New(pktType)
	w := &pk.W

	var secretKey uint16
	if p, ok := sess.participants[recipientUserID]; ok {
		secretKey = p.SecretKey
	}

	w.UnsignedInt(uint32(len(sess.participants))) // Game+0x35c
	w.UnsignedInt(sess.seed)                      // RNG seed
	w.UnsignedShort(secretKey)                    // UDP secret key
	w.UnsignedInt(sess.spec.OnlineMode)           // 1=matchmaking, 4=custom
	w.UnsignedInt(0)                              // unused
	w.UnsignedInt(sess.spec.PlaylistID)           // playlistID
	w.UnsignedInt(sess.spec.HeroesPerPlayer)      // heroes per player
	w.UnsignedInt(sess.matchID)                   // match session ID
	w.UnsignedInt(1)                              // region / sub-id
	w.UnsignedInt(1)                              // game server ID
	w.Bool(sess.spec.HasHandicaps)
	sess.spec.Settings.WriteTo(w)

	for _, ent := range sess.entities {
		w.Bool(true)
		if !ent.IsBot {
			pl := ent.Player
			isLocal := pl.UserID == recipientUserID
			w.UnsignedInt(pl.PlatformID)
			w.String(pl.Name)
			w.String(pl.ClanName)
			w.UnsignedInt(pl.ClanTier)
			w.UnsignedInt(ent.EntID)
			w.UnsignedInt(pl.UserID)
			w.UnsignedInt(pl.InputIndex)
			w.UnsignedInt(0) // gamesPlayed
			w.Bool(isLocal)  // v30: isLocal
			w.Bool(ent.IsGuest)
			w.Bool(false) // v32: isBot
			w.UnsignedInt(pl.InputIndex)
			w.UnsignedInt(pl.ColorID)
			w.UnsignedInt(pl.SpawnBotID)
			w.UnsignedInt(pl.CompanionID)
			w.UnsignedInt(pl.EmitterGroupID)
			w.UnsignedInt(0) // trailEffectID
			w.UnsignedInt(0) // playerThemeID
			for i := 0; i < 8; i++ {
				w.UnsignedInt(0) // taunt slots 0..7
			}
			w.UnsignedShort(0) // winTaunt
			w.UnsignedShort(0) // loseTaunt
			w.Bool(false)      // ownedTauntMasks BitMaskArray (empty)
			w.UnsignedShort(pl.AvatarID)
			w.UnsignedInt(pl.PodiumID)
			w.UnsignedShort(pl.MonikerID)
			w.UnsignedShort(uint16(pl.Team))
			w.UnsignedInt(0) // +0xa0
			w.UnsignedInt(0) // botDifficulty
			w.String(pl.PlatformUserID)
			for i := uint32(0); i < sess.spec.HeroesPerPlayer; i++ {
				h := heroSelection{HeroID: 3, HeroLevel: 1}
				if int(i) < len(pl.Heroes) {
					h = pl.Heroes[i]
				}
				w.UnsignedInt(h.HeroID)
				w.UnsignedInt(h.CostumeID)
				w.Bool(h.IsRandom)
				w.UnsignedInt(h.RuneIndex)
				w.UnsignedInt(h.WeaponSkins)
				w.UnsignedInt(h.HeroLevel)
			}
			if sess.spec.HasHandicaps {
				pl.Handicap.WriteTo(w)
			}
		} else {
			b := ent.Bot
			w.UnsignedInt(platformNone)
			w.String("Bot")
			w.String("")
			w.UnsignedInt(0)
			w.UnsignedInt(ent.EntID)
			w.UnsignedInt(0) // userID
			w.UnsignedInt(0) // playerSlot
			w.UnsignedInt(0) // gamesPlayed
			w.Bool(false)    // isLocal
			w.Bool(false)    // isGuest
			w.Bool(true)     // isBot
			w.UnsignedInt(0) // deviceIndex
			w.UnsignedInt(b.ColorID)
			w.UnsignedInt(b.SpawnBotID)
			w.UnsignedInt(0)
			w.UnsignedInt(0)
			w.UnsignedInt(0)
			w.UnsignedInt(0)
			for i := 0; i < 8; i++ {
				w.UnsignedInt(0)
			}
			w.UnsignedShort(0)
			w.UnsignedShort(0)
			w.Bool(false)
			w.UnsignedShort(0)
			w.UnsignedInt(0)
			w.UnsignedShort(0)
			w.UnsignedShort(uint16(b.Team))
			w.UnsignedInt(0)
			w.UnsignedInt(b.Difficulty)
			w.String("")
			for i := uint32(0); i < sess.spec.HeroesPerPlayer; i++ {
				h := heroSelection{HeroID: 3, IsRandom: true, HeroLevel: 1}
				if int(i) < len(b.Heroes) {
					h = b.Heroes[i]
				}
				w.UnsignedInt(h.HeroID)
				w.UnsignedInt(h.CostumeID)
				w.Bool(h.IsRandom)
				w.UnsignedInt(h.RuneIndex)
				w.UnsignedInt(h.WeaponSkins)
				w.UnsignedInt(h.HeroLevel)
			}
			if sess.spec.HasHandicaps {
				b.Handicap.WriteTo(w)
			}
		}
	}
	w.Bool(false)
	return pk.Finish()
}

// encodePlayerInputBundle builds PLAYER_INPUT_BUNDLE (10309),
// read by LinkUpdater_obj::ReadInputBundleGame (0x8a07e0).
func encodePlayerInputBundle(serverTime uint32, entries []inputEntry) *netlib.Packet {
	pk := netlib.New(netlib.PlayerInputBundle)
	pk.W.UnsignedInt(serverTime)
	pk.W.UnsignedInt(uint32(len(entries)))
	for _, e := range entries {
		pk.W.WriteBits(4, uint64(e.EntID&0xf))
		pk.W.UnsignedInt(e.Timestamp)
		pk.W.WriteBits(14, uint64(e.InputState&0x3fff))
	}
	return pk.Finish()
}

// seqGreater16 compares 16-bit wrapping sequence numbers (a > b mod 65536).
func seqGreater16(a, b uint16) bool {
	return int16(a-b) > 0
}
