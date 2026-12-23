package main

import (
	"bufio"
	"net"
	"testing"
	"time"

	"openpak/brawlhalla/netlib"
)

type testClient struct {
	t            *testing.T
	conn         net.Conn
	r            *bufio.Reader
	brawlhallaID uint32
}

func dialUserClient(t *testing.T, addr, name, token string) *testClient {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial user server: %v", err)
	}
	tc := &testClient{t: t, conn: c, r: bufio.NewReader(c)}
	t.Cleanup(func() { _ = c.Close() })

	// 1. Handshake
	hs := netlib.New(netlib.ClientServerTcpHandshake)
	hs.W.String(handshakeBanner)
	tc.send(hs.Finish())

	// 2. Version
	ver := netlib.New(netlib.LoginVersion)
	ver.W.UnsignedInt(10110)
	ver.W.UnsignedInt(0)
	tc.send(ver.Finish())

	// 3. Challenge
	chalPkt := tc.expectType(netlib.LoginChallenge)
	chal := netlib.NewReader(chalPkt.Payload).String()
	if len(chal) == 0 {
		t.Fatal("empty challenge")
	}
	key := chal[0]

	// 4. Switch auth
	xored := make([]byte, len(token))
	for i := range token {
		xored[i] = token[i] ^ key
	}
	auth := netlib.New(netlib.LoginAuthenticateSwitch)
	auth.W.String(name)
	auth.W.UnsignedInt(uint32(len(xored)))
	auth.W.Raw(xored)
	auth.W.UnsignedInt(26)
	tc.send(auth.Finish())

	// 5. BEGIN_LOBBY
	lobbyPkt := tc.expectType(netlib.BeginLobby)
	r := netlib.NewReader(lobbyPkt.Payload)
	gotName := r.String()
	id := r.UnsignedInt()
	if gotName != name || id == 0 {
		t.Fatalf("BEGIN_LOBBY got name=%q id=%d", gotName, id)
	}
	tc.brawlhallaID = id
	return tc
}

func (tc *testClient) send(p *netlib.Packet) {
	tc.t.Helper()
	raw, err := p.Encode()
	if err != nil {
		tc.t.Fatalf("encode pkt %d: %v", p.Type, err)
	}
	if _, err := tc.conn.Write(raw); err != nil {
		tc.t.Fatalf("write pkt %d: %v", p.Type, err)
	}
}

func (tc *testClient) read() *netlib.Packet {
	tc.t.Helper()
	_ = tc.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	p, err := netlib.ReadPacket(tc.r)
	if err != nil {
		tc.t.Fatalf("read packet: %v", err)
	}
	return p
}

func (tc *testClient) expectType(want uint16) *netlib.Packet {
	tc.t.Helper()
	p := tc.read()
	if p.Type != want {
		tc.t.Fatalf("got packet type %d, want %d", p.Type, want)
	}
	return p
}

func startTestStack(t *testing.T) (userAddr string, gameTCPAddr string, gameUDPAddr *net.UDPAddr, gs *gameServer) {
	t.Helper()
	prevDev := *devTrust
	*devTrust = true
	t.Cleanup(func() { *devTrust = prevDev })

	gameTCPLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gameTCPLn.Close() })

	udpListenAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gameUDPConn, err := net.ListenUDP("udp", udpListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gameUDPConn.Close() })

	tcpPort := uint32(gameTCPLn.Addr().(*net.TCPAddr).Port)
	udpPort := uint16(gameUDPConn.LocalAddr().(*net.UDPAddr).Port)
	gs = newGameServer("127.0.0.1", tcpPort, udpPort)
	go gs.serveUDP(gameUDPConn)
	go func() {
		for {
			c, err := gameTCPLn.Accept()
			if err != nil {
				return
			}
			go gs.serveTCP(c)
		}
	}()

	srv := newServer(identityClient{}, gs)
	userLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = userLn.Close() })
	go func() {
		for {
			c, err := userLn.Accept()
			if err != nil {
				return
			}
			go srv.serveUser(c)
		}
	}()

	return userLn.Addr().String(), gameTCPLn.Addr().String(), gameUDPConn.LocalAddr().(*net.UDPAddr), gs
}

// verifyReadSettings consumes LinkUpdater_obj::ReadSettings (0x8a9ca0) and returns handicapsEnabled.
func verifyReadSettings(t *testing.T, r *netlib.Reader) (playlistID uint32, handicaps bool) {
	t.Helper()
	playlistID = r.UnsignedInt()
	_ = r.UnsignedInt() // customGameTypeID
	if playlistID == 0 {
		_ = r.UnsignedShort() // extraMode
		_ = netlib.ReadGameSettings(r)
	}
	_ = r.UnsignedInt()   // privacyFlags
	_ = r.Byte()          // privacyByte
	_ = r.UnsignedShort() // levelSelectMode
	_ = r.Bool()          // field98
	handicaps = r.Bool()
	return playlistID, handicaps
}

// verifyReadPlayerInfo consumes LinkUpdater_obj::ReadPlayerInfo (0x8a88a0).
func verifyReadPlayerInfo(t *testing.T, r *netlib.Reader) (isBot bool, id uint32, heroID uint32) {
	t.Helper()
	isBot = r.Bool()
	id = r.UnsignedInt()
	if !isBot {
		_ = r.String()      // name
		_ = r.String()      // clan
		_ = r.UnsignedInt() // clanTier
		_ = r.UnsignedInt() // platform
		_ = r.UnsignedInt() // subPlatform
		_ = r.String()      // platformUserID
		_ = r.UnsignedInt() // guestIdx
		_ = r.UnsignedInt() // inputIdx
	}
	_ = r.UnsignedInt()   // team
	_ = r.UnsignedInt()   // locked
	_ = r.UnsignedInt()   // color
	_ = r.UnsignedInt()   // spawnbot
	_ = r.UnsignedInt()   // companion
	_ = r.UnsignedInt()   // emitter
	_ = r.UnsignedShort() // avatar
	_ = r.UnsignedInt()   // podium
	_ = r.UnsignedShort() // moniker
	_ = r.Bool()          // flag
	n := r.UnsignedInt()
	for i := uint32(0); i < n; i++ {
		_ = r.Bool()        // isRandom
		_ = r.Bool()        // isBase
		h := r.UnsignedInt()
		if i == 0 {
			heroID = h
		}
		_ = r.UnsignedInt() // costume
		_ = r.UnsignedInt() // rune
		_ = r.UnsignedInt() // weapons
		_ = r.UnsignedInt() // level
		_ = r.UnsignedInt() // xp
	}
	return isBot, id, heroID
}

// verifyReadWelcome consumes Game_obj::ReadWelcome (0xa82ef0) completely and returns
// (secretKey, localEntID, entityCount).
func verifyReadWelcome(t *testing.T, payload []byte) (secretKey uint16, localEntID uint32, entCount int) {
	t.Helper()
	r := netlib.NewReader(payload)
	_ = r.UnsignedInt() // numParticipants
	seed := r.UnsignedInt()
	if seed == 0 {
		t.Fatal("welcome seed is 0")
	}
	secretKey = r.UnsignedShort()
	_ = r.UnsignedInt() // onlineMode
	_ = r.UnsignedInt() // unused
	_ = r.UnsignedInt() // playlistID
	heroesPerPlayer := r.UnsignedInt()
	_ = r.UnsignedInt() // matchID
	_ = r.UnsignedInt() // region
	_ = r.UnsignedInt() // serverID
	hasHandicaps := r.Bool()
	_ = netlib.ReadGameSettings(r)

	for r.Bool() {
		entCount++
		_ = r.UnsignedInt() // platform
		_ = r.String()      // name
		_ = r.String()      // clan
		_ = r.UnsignedInt() // clanTier
		entID := r.UnsignedInt()
		_ = r.UnsignedInt() // userID
		_ = r.UnsignedInt() // playerSlot
		_ = r.UnsignedInt() // gamesPlayed
		isLocal := r.Bool()
		isGuest := r.Bool()
		_ = r.Bool() // isBot
		if isLocal && !isGuest {
			localEntID = entID
		}
		_ = r.UnsignedInt() // deviceIdx
		_ = r.UnsignedInt() // color
		_ = r.UnsignedInt() // spawnbot
		_ = r.UnsignedInt() // companion
		_ = r.UnsignedInt() // emitter
		_ = r.UnsignedInt() // trail
		_ = r.UnsignedInt() // theme
		for i := 0; i < 8; i++ {
			_ = r.UnsignedInt() // taunts
		}
		_ = r.UnsignedShort() // winTaunt
		_ = r.UnsignedShort() // loseTaunt
		for r.Bool() {        // ownedTauntMasks (groups of 2)
			_ = r.UnsignedInt()
			_ = r.UnsignedInt()
		}
		_ = r.UnsignedShort() // avatar
		_ = r.UnsignedInt()   // podium
		_ = r.UnsignedShort() // moniker
		_ = r.UnsignedShort() // team
		_ = r.UnsignedInt()   // +0xa0
		_ = r.UnsignedInt()   // botDifficulty
		_ = r.String()        // platformUserID
		for i := uint32(0); i < heroesPerPlayer; i++ {
			_ = r.UnsignedInt() // heroID
			_ = r.UnsignedInt() // costume
			_ = r.Bool()        // isRandom
			_ = r.UnsignedInt() // rune
			_ = r.UnsignedInt() // weapons
			_ = r.UnsignedInt() // level
		}
		if hasHandicaps {
			_ = netlib.ReadHandicapSettings(r)
		}
	}
	if r.Err() != nil || r.Remaining() >= 8 {
		t.Fatalf("ReadWelcome parse error: err=%v remaining=%d bits", r.Err(), r.Remaining())
	}
	return secretKey, localEntID, entCount
}

func TestCustomRoomToGameServerRelayFlow(t *testing.T) {
	uAddr, _, gUDPAddr, _ := startTestStack(t)

	p1 := dialUserClient(t, uAddr, "Alice", "tok-alice")
	p2 := dialUserClient(t, uAddr, "Bob", "tok-bob")

	// 1. Alice creates a public custom room.
	cr := netlib.New(netlib.CustomGameCreate)
	cr.W.UnsignedInt(0) // public
	cr.W.UnsignedInt(0) // custom (no playlist)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(4) // max players
	cr.W.Bool(false)
	cr.W.Bool(true)
	p1.send(cr.Finish())

	joined1 := p1.expectType(netlib.CustomGameRecvJoined)
	jr := netlib.NewReader(joined1.Payload)
	roomID := jr.UnsignedInt()
	_ = jr.UnsignedInt() // regionID
	_, hc := verifyReadSettings(t, jr)
	_ = jr.Bool()
	leader := jr.UnsignedInt()
	if leader != p1.brawlhallaID {
		t.Fatalf("leader=%d want %d", leader, p1.brawlhallaID)
	}
	_ = jr.Bool() // isSpectator
	_ = jr.Bool()
	_ = jr.Bool()
	_ = jr.UnsignedInt()
	_ = jr.String() // description
	_ = jr.Bool()
	humanCount := 0
	for jr.Bool() {
		humanCount++
		verifyReadPlayerInfo(t, jr)
		if hc {
			_ = netlib.ReadHandicapSettings(jr)
		}
	}
	if humanCount != 1 {
		t.Fatalf("expected 1 player in new room, got %d", humanCount)
	}
	if jr.Bool() || jr.Bool() || jr.Bool() { // bots, pending, spectators all empty
		t.Fatal("expected empty bots/pending/spectators")
	}
	if jr.Err() != nil || jr.Remaining() >= 8 {
		t.Fatalf("CUSTOM_GAME_RECV_JOINED trailing bits: err=%v rem=%d", jr.Err(), jr.Remaining())
	}

	// 2. Bob asks for the public room list and finds Alice's room.
	p2.send(netlib.New(netlib.CustomGameAskGameList).Finish())
	rlPkt := p2.expectType(netlib.ReceiveRoomlist)
	rlr := netlib.NewReader(rlPkt.Payload)
	if !rlr.Bool() {
		t.Fatal("expected at least 1 public room in room list")
	}
	if gotID := rlr.UnsignedInt(); gotID != roomID {
		t.Fatalf("roomlist roomID=%d want %d", gotID, roomID)
	}
	_ = rlr.UnsignedInt()
	_ = rlr.UnsignedInt()
	_ = rlr.UnsignedInt()
	if gotLeader := rlr.String(); gotLeader != "Alice" {
		t.Fatalf("roomlist leader=%q want Alice", gotLeader)
	}
	_ = rlr.String()
	_ = rlr.UnsignedInt()
	_ = rlr.String()
	_ = rlr.UnsignedInt()
	_ = rlr.UnsignedInt()
	_ = rlr.UnsignedInt()
	_ = rlr.Bool()
	_ = rlr.UnsignedShort()
	_ = netlib.ReadGameSettings(rlr)
	if rlr.Bool() || rlr.Bool() {
		t.Fatal("expected empty friend lists in roomlist")
	}
	_ = rlr.Bool() // handicaps
	if rlr.Bool() || rlr.Err() != nil || rlr.Remaining() >= 8 {
		t.Fatalf("roomlist trailing: err=%v rem=%d", rlr.Err(), rlr.Remaining())
	}

	// 3. Bob joins Alice's room.
	jn := netlib.New(netlib.CustomGameJoin)
	jn.W.UnsignedInt(roomID)
	jn.W.Bool(false)
	jn.W.Bool(false)
	p2.send(jn.Finish())

	_ = p2.expectType(netlib.CustomGameRecvJoined)
	ann := p1.expectType(netlib.CustomGameAnnounceJoin)
	ar := netlib.NewReader(ann.Payload)
	if ar.Bool() { // isBot
		t.Fatal("expected human announce join")
	}
	_, joinedUID, _ := verifyReadPlayerInfo(t, ar)
	_ = ar.Bool() // promoted
	if joinedUID != p2.brawlhallaID || ar.Err() != nil || ar.Remaining() >= 8 {
		t.Fatalf("announce join mismatch uid=%d err=%v rem=%d", joinedUID, ar.Err(), ar.Remaining())
	}

	// 4. Alice updates settings (with custom room description!).
	us := netlib.New(netlib.CustomGameUpdateSettings)
	us.W.UnsignedInt(0) // playlistID=0 (custom)
	us.W.UnsignedInt(0) // customGameTypeID
	us.W.UnsignedShort(0)
	gs := netlib.DefaultGameSettings()
	gs.StartingLives = 5
	gs.Flags = 1 // teams enabled
	gs.WriteTo(&us.W)
	us.W.UnsignedInt(0)
	us.W.Byte(0)
	us.W.String("OpenPak 1v1")
	us.W.UnsignedShort(levelSelectVoting)
	us.W.Bool(false)
	us.W.Bool(false)
	p1.send(us.Finish())

	for _, c := range []*testClient{p1, p2} {
		sp := c.expectType(netlib.CustomGameRecvSettings)
		sr := netlib.NewReader(sp.Payload)
		if pl, _ := verifyReadSettings(t, sr); pl != 0 || sr.Err() != nil || sr.Remaining() >= 8 {
			t.Fatalf("settings broadcast parse failed: err=%v rem=%d", sr.Err(), sr.Remaining())
		}
	}

	// 5. Alice selects legend 7 (Gnash) and locks in; Bob selects team 2.
	sc := netlib.New(netlib.CustomGameSetCharacter)
	sc.W.Bool(false)      // isBot
	sc.W.UnsignedInt(0)   // inputIndex
	sc.W.UnsignedInt(1)   // colorID
	sc.W.Bool(true)       // locked
	sc.W.UnsignedInt(0)   // spawnbot
	sc.W.UnsignedInt(0)   // companion
	sc.W.UnsignedInt(0)   // emitter
	sc.W.UnsignedInt(1)   // heroCount
	sc.W.Bool(false)      // isRandom
	sc.W.Bool(true)       // isBase
	sc.W.UnsignedInt(7)   // heroID
	sc.W.UnsignedInt(0)   // costume
	sc.W.UnsignedInt(1)   // rune
	sc.W.UnsignedInt(0)   // weaponSkins
	p1.send(sc.Finish())

	for _, c := range []*testClient{p1, p2} {
		cp := c.expectType(netlib.CustomGameRecvCharacter)
		cr := netlib.NewReader(cp.Payload)
		_, uid, hid := verifyReadPlayerInfo(t, cr)
		_ = cr.Bool()
		if uid != p1.brawlhallaID || hid != 7 || cr.Err() != nil || cr.Remaining() >= 8 {
			t.Fatalf("recv char mismatch uid=%d hid=%d err=%v rem=%d", uid, hid, cr.Err(), cr.Remaining())
		}
	}

	st := netlib.New(netlib.CustomGameSetTeam)
	st.W.Bool(false)
	st.W.UnsignedInt(p2.brawlhallaID)
	st.W.UnsignedInt(0) // inputIdx
	st.W.UnsignedInt(2) // team 2
	p2.send(st.Finish())

	for _, c := range []*testClient{p1, p2} {
		tp := c.expectType(netlib.CustomGameRecvTeam)
		tr := netlib.NewReader(tp.Payload)
		if tr.Bool() || tr.UnsignedInt() != p2.brawlhallaID || tr.UnsignedInt() != 2 || tr.UnsignedInt() != 0 || tr.Err() != nil || tr.Remaining() >= 8 {
			t.Fatalf("recv team mismatch err=%v rem=%d", tr.Err(), tr.Remaining())
		}
	}

	// 6. Alice enters Level Select; both players vote for level 5 -> launches match!
	p1.send(netlib.New(netlib.EnterLevelSelect).Finish())
	for _, c := range []*testClient{p1, p2} {
		els := c.expectType(netlib.CustomGameRecvEnterLevelSelect)
		er := netlib.NewReader(els.Payload)
		if !er.Bool() {
			t.Fatal("EnterLevelSelect rejected")
		}
		hCount := er.UnsignedInt()
		pCount := 0
		for er.Bool() {
			pCount++
			_ = er.UnsignedInt() // uid
			_ = er.UnsignedInt() // inputIdx
			_ = er.UnsignedInt() // colorID
			for i := uint32(0); i < hCount; i++ {
				_ = er.Bool()
				_ = er.UnsignedInt()
				_ = er.UnsignedInt()
				_ = er.UnsignedInt()
				_ = er.UnsignedInt()
			}
		}
		if pCount != 2 || er.Err() != nil || er.Remaining() >= 8 {
			t.Fatalf("ReadGroupHeroData mismatch pCount=%d err=%v rem=%d", pCount, er.Err(), er.Remaining())
		}
	}

	vote := func(c *testClient, lvl uint32) {
		v := netlib.New(netlib.LevelSelectChoice)
		v.W.UnsignedInt(0)
		v.W.UnsignedInt(lvl)
		v.W.Bool(false) // vote, not strike
		c.send(v.Finish())
	}
	vote(p1, 5)
	_ = p1.expectType(netlib.CustomGameRecvChoiceLevelSelect)
	_ = p2.expectType(netlib.CustomGameRecvChoiceLevelSelect)

	vote(p2, 5)
	_ = p1.expectType(netlib.CustomGameRecvChoiceLevelSelect)
	_ = p2.expectType(netlib.CustomGameRecvChoiceLevelSelect)

	// Both receive winner + GAMESERVER_READY (2434).
	type readyInfo struct {
		uid     uint32
		levelID uint32
		token   string
		host    string
		tcpPort uint32
		udpPort uint16
	}
	readReady := func(c *testClient) readyInfo {
		wp := c.expectType(netlib.RecvWinnerLevelSelect)
		wr := netlib.NewReader(wp.Payload)
		if got := wr.UnsignedInt(); got != 5 {
			t.Fatalf("winner level=%d want 5", got)
		}
		gp := c.expectType(netlib.GameserverReady)
		gr := netlib.NewReader(gp.Payload)
		info := readyInfo{
			uid:     gr.UnsignedInt(),
			levelID: gr.UnsignedInt(),
			token:   gr.String(),
			host:    gr.String(),
			tcpPort: gr.UnsignedInt(),
			udpPort: gr.UnsignedShort(),
		}
		isRejoin := gr.Bool()
		if isRejoin || gr.Err() != nil || gr.Remaining() >= 8 {
			t.Fatalf("GAMESERVER_READY parse error err=%v rem=%d", gr.Err(), gr.Remaining())
		}
		return info
	}
	r1 := readReady(p1)
	r2 := readReady(p2)
	if r1.uid != p1.brawlhallaID || r2.uid != p2.brawlhallaID || r1.token == "" || r2.token == "" || r1.token == r2.token {
		t.Fatalf("unexpected GAMESERVER_READY tokens: r1=%+v r2=%+v", r1, r2)
	}

	// 7. Both clients connect to the Game Server via TCP and send GAMESERVER_LOGIN (10400).
	connectGame := func(info readyInfo) (*testClient, uint16, uint32) {
		addr := net.JoinHostPort(info.host, itoa(int(info.tcpPort)))
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial game server %s: %v", addr, err)
		}
		gc := &testClient{t: t, conn: c, r: bufio.NewReader(c), brawlhallaID: info.uid}
		t.Cleanup(func() { _ = c.Close() })

		login := netlib.New(netlib.GameserverLogin)
		login.W.UnsignedInt(info.uid)
		login.W.String(info.token)
		pkt := login.Finish()
		pkt.Sender = info.uid // HasSender(10400) == true
		gc.send(pkt)

		wp := gc.expectType(netlib.Welcome)
		secKey, localEnt, entCount := verifyReadWelcome(t, wp.Payload)
		if entCount != 2 || localEnt == 0 || secKey == 0 {
			t.Fatalf("WELCOME unexpected: entCount=%d localEnt=%d secKey=%d", entCount, localEnt, secKey)
		}
		return gc, secKey, localEnt
	}
	g1, key1, ent1 := connectGame(r1)
	g2, key2, ent2 := connectGame(r2)
	if ent1 == ent2 {
		t.Fatalf("both clients got same local entID %d", ent1)
	}

	// 8. Both send ENT_READY_TO_START (10409) -> both receive GAME_TIMER (10313) with startOnlinePlay=true.
	g1.send(netlib.New(netlib.EntReadyToStart).Finish())
	g2.send(netlib.New(netlib.EntReadyToStart).Finish())

	for _, gc := range []*testClient{g1, g2} {
		gt := gc.expectType(netlib.GameTimer)
		gtr := netlib.NewReader(gt.Payload)
		start := gtr.Bool()
		_ = gtr.UnsignedInt()
		if !start || gtr.Err() != nil || gtr.Remaining() >= 8 {
			t.Fatalf("GAME_TIMER unexpected: start=%v err=%v rem=%d", start, gtr.Err(), gtr.Remaining())
		}
	}

	// 9. Client 1 sends PLAYER_INPUT (10407) over UDP indexed datagram -> gets LastUdpIndexRecv (10) ACK,
	//    and Client 2 receives PLAYER_INPUT_BUNDLE (10309) over TCP fallback (since Client 2 has no UDP endpoint yet).
	udp1, err := net.DialUDP("udp", nil, gUDPAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp1.Close() })

	in1 := netlib.New(netlib.PlayerInput)
	in1.W.WriteBits(4, uint64(ent1))
	in1.W.UnsignedInt(160)
	in1.W.WriteBits(14, 0x05a5)
	d1 := &netlib.UDPClientDatagram{
		UserID:     p1.brawlhallaID,
		SecretKey:  key1,
		IsIndexed:  true,
		FirstIndex: 1,
		Packets:    []*netlib.Packet{in1.Finish()},
	}
	rawUDP1, err := d1.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := udp1.Write(rawUDP1); err != nil {
		t.Fatal(err)
	}

	// Verify Client 1 receives LastUdpIndexRecv(1) ACK over UDP.
	_ = udp1.SetReadDeadline(time.Now().Add(2 * time.Second))
	ackBuf := make([]byte, 512)
	n, err := udp1.Read(ackBuf)
	if err != nil {
		t.Fatalf("read UDP ack: %v", err)
	}
	ackFrame, err := netlib.DecodeUDPServerDatagram(ackBuf[:n])
	if err != nil || ackFrame.IsIndexed || len(ackFrame.Packets) != 1 || ackFrame.Packets[0].Type != netlib.LastUdpIndexRecv {
		t.Fatalf("unexpected UDP ack frame: %+v err=%v", ackFrame, err)
	}
	if ackIdx := netlib.NewReader(ackFrame.Packets[0].Payload).UnsignedShort(); ackIdx != 1 {
		t.Fatalf("UDP ack index=%d want 1", ackIdx)
	}

	// Verify Client 2 receives PLAYER_INPUT_BUNDLE (10309) over TCP fallback.
	bp := g2.expectType(netlib.PlayerInputBundle)
	br := netlib.NewReader(bp.Payload)
	_ = br.UnsignedInt() // serverTime
	if cnt := br.UnsignedInt(); cnt != 1 {
		t.Fatalf("bundle count=%d want 1", cnt)
	}
	gotEnt := uint32(br.ReadBits(4))
	gotTS := br.UnsignedInt()
	gotState := br.ReadBits(14)
	if gotEnt != ent1 || gotTS != 160 || gotState != 0x05a5 || br.Err() != nil || br.Remaining() >= 8 {
		t.Fatalf("input bundle mismatch ent=%d ts=%d state=0x%x err=%v rem=%d", gotEnt, gotTS, gotState, br.Err(), br.Remaining())
	}

	// 10. Client 2 sends PLAYER_INPUT via TCP_INDEXED_PACKET (10316) -> Client 1 receives it over UDP!
	in2 := netlib.New(netlib.PlayerInput)
	in2.W.WriteBits(4, uint64(ent2))
	in2.W.UnsignedInt(176)
	in2.W.WriteBits(14, 0x1234)
	tcpIdx := &netlib.TCPIndexedPayload{
		LastAckIndex: 0,
		FirstIndex:   1,
		Packets:      []*netlib.Packet{in2.Finish()},
	}
	tcpIdxBytes, err := tcpIdx.Encode()
	if err != nil {
		t.Fatal(err)
	}
	g2.send(&netlib.Packet{Type: netlib.TcpIndexedPacket, Payload: tcpIdxBytes})

	_ = udp1.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = udp1.Read(ackBuf)
	if err != nil {
		t.Fatalf("read UDP input bundle for client 1: %v", err)
	}
	srvFrame, err := netlib.DecodeUDPServerDatagram(ackBuf[:n])
	if err != nil || len(srvFrame.Packets) != 1 || srvFrame.Packets[0].Type != netlib.PlayerInputBundle {
		t.Fatalf("unexpected UDP input bundle frame: %+v err=%v", srvFrame, err)
	}
	br2 := netlib.NewReader(srvFrame.Packets[0].Payload)
	_ = br2.UnsignedInt()
	if br2.UnsignedInt() != 1 || uint32(br2.ReadBits(4)) != ent2 || br2.UnsignedInt() != 176 || br2.ReadBits(14) != 0x1234 {
		t.Fatal("client 1 received wrong input over UDP")
	}

	// 11. Lag measurement echo (PLAYER_INPUT_NO_OP 10408) over UDP for Client 2.
	udp2, err := net.DialUDP("udp", nil, gUDPAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp2.Close() })
	noop := netlib.New(netlib.PlayerInputNoOp)
	noop.W.UnsignedInt(12345)
	noop.W.UnsignedInt(9)
	nd := &netlib.UDPClientDatagram{
		UserID:    p2.brawlhallaID,
		SecretKey: key2,
		IsIndexed: false,
		Packets:   []*netlib.Packet{noop.Finish()},
	}
	rawNoop, _ := nd.Encode()
	if _, err := udp2.Write(rawNoop); err != nil {
		t.Fatal(err)
	}
	_ = udp2.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = udp2.Read(ackBuf)
	if err != nil {
		t.Fatalf("read UDP noop echo: %v", err)
	}
	noopFrame, err := netlib.DecodeUDPServerDatagram(ackBuf[:n])
	if err != nil || len(noopFrame.Packets) != 1 || noopFrame.Packets[0].Type != netlib.PlayerInputNoOp {
		t.Fatalf("unexpected noop echo: %+v err=%v", noopFrame, err)
	}
	nr := netlib.NewReader(noopFrame.Packets[0].Payload)
	if nr.UnsignedInt() != 12345 || nr.UnsignedInt() != 9 {
		t.Fatal("noop echo values mismatch")
	}

	// 12. Win state & exit to lobby.
	ws := netlib.New(netlib.ClientToServerWinState)
	ws.W.UnsignedInt(60000)
	ws.W.Bool(true)
	ws.W.UnsignedInt(0)
	gs.WriteTo(&ws.W)
	ws.W.Bool(true)
	ws.W.UnsignedInt(ent1)
	ws.W.UnsignedInt(3)
	ws.W.UnsignedInt(2)
	ws.W.Float(45.5)
	ws.W.Bool(false)
	g1.send(ws.Finish())

	for _, gc := range []*testClient{g1, g2} {
		wp := gc.expectType(netlib.GameToClientMapWinState)
		wr := netlib.NewReader(wp.Payload)
		if !wr.Bool() {
			t.Fatal("expected placing entry in win state")
		}
		if wr.UnsignedInt() != ent1 {
			t.Fatal("wrong winner entID")
		}
		_ = wr.UnsignedInt()   // uid
		_ = wr.String()        // name
		_ = wr.String()        // clan
		_ = wr.UnsignedShort() // place
		_ = wr.UnsignedInt()   // score
		_ = wr.UnsignedShort() // kos/lives
		_ = wr.Bool()          // disconnected
		if wr.Bool() || wr.Err() != nil || wr.Remaining() >= 8 {
			t.Fatalf("win state trailing: err=%v rem=%d", wr.Err(), wr.Remaining())
		}
	}

	g1.send(netlib.New(netlib.ExitGameserver).Finish())
	sul := g1.expectType(netlib.SendUserLobby)
	sr := netlib.NewReader(sul.Payload)
	if sr.Bool() || sr.String() != "" || sr.Err() != nil {
		t.Fatalf("SEND_USER_LOBBY mismatch: err=%v", sr.Err())
	}
}

func TestMatchmakingQueuePairAndLeave(t *testing.T) {
	uAddr, _, _, _ := startTestStack(t)

	p1 := dialUserClient(t, uAddr, "QueueOne", "tok-q1")
	p2 := dialUserClient(t, uAddr, "QueueTwo", "tok-q2")

	// Player 1 joins matchmaking, then leaves queue cleanly.
	p1.send(netlib.New(netlib.MatchmakingJoin).Finish())
	_ = p1.expectType(netlib.MatchmakingRecvJoin)
	_ = p1.expectType(netlib.MatchmakingAnnouncePlayers)

	p1.send(netlib.New(netlib.MatchmakingLeave).Finish())
	lv := p1.expectType(netlib.MatchmakingReceiveLeaveQueue)
	if netlib.NewReader(lv.Payload).Bool() {
		t.Fatal("expected silentHide=false on MatchmakingReceiveLeaveQueue")
	}

	// Now both players queue -> paired immediately into a match.
	p1.send(netlib.New(netlib.MatchmakingJoin).Finish())
	_ = p1.expectType(netlib.MatchmakingRecvJoin)
	_ = p1.expectType(netlib.MatchmakingAnnouncePlayers)

	p2.send(netlib.New(netlib.MatchmakingJoin).Finish())
	_ = p2.expectType(netlib.MatchmakingRecvJoin)
	_ = p2.expectType(netlib.MatchmakingAnnouncePlayers)

	for _, c := range []*testClient{p1, p2} {
		cd := c.expectType(netlib.CountdownStart)
		cdr := netlib.NewReader(cd.Payload)
		if cdr.UnsignedInt() == 0 {
			t.Fatal("expected non-zero countdown")
		}
		_ = cdr.String()
		ready := c.expectType(netlib.GameserverReady)
		rr := netlib.NewReader(ready.Payload)
		if rr.UnsignedInt() != c.brawlhallaID {
			t.Fatalf("wrong userID in GAMESERVER_READY")
		}
	}
}

func TestRoomModerationBanFullAndDemote(t *testing.T) {
	uAddr, _, _, _ := startTestStack(t)

	host := dialUserClient(t, uAddr, "Host", "tok-host")
	guest := dialUserClient(t, uAddr, "Guest", "tok-guest")
	third := dialUserClient(t, uAddr, "Third", "tok-third")

	// Host creates a 2-player room.
	cr := netlib.New(netlib.CustomGameCreate)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(2) // max 2 players
	cr.W.Bool(false)
	cr.W.Bool(true)
	host.send(cr.Finish())
	roomID := netlib.NewReader(host.expectType(netlib.CustomGameRecvJoined).Payload).UnsignedInt()

	// Guest joins.
	jn := netlib.New(netlib.CustomGameJoin)
	jn.W.UnsignedInt(roomID)
	jn.W.Bool(false)
	jn.W.Bool(false)
	guest.send(jn.Finish())
	_ = guest.expectType(netlib.CustomGameRecvJoined)
	_ = host.expectType(netlib.CustomGameAnnounceJoin)

	// Third player tries to join full room -> CUSTOM_GAME_RECV_JOINED_FULL (2447).
	jn3 := netlib.New(netlib.CustomGameJoin)
	jn3.W.UnsignedInt(roomID)
	jn3.W.Bool(false)
	jn3.W.Bool(false)
	third.send(jn3.Finish())
	full := third.expectType(netlib.CustomGameRecvJoinedFull)
	if netlib.NewReader(full.Payload).UnsignedInt() != roomID {
		t.Fatal("wrong roomID in CUSTOM_GAME_RECV_JOINED_FULL")
	}

	// Host bans Guest -> Guest gets CUSTOM_GAME_RECV_REMOVED_FROM_GROUP(1=Banned) and cannot rejoin.
	ban := netlib.New(netlib.CustomGameBan)
	ban.W.UnsignedInt(guest.brawlhallaID)
	host.send(ban.Finish())
	_ = host.expectType(netlib.CustomGameRecvLeave)
	rem := guest.expectType(netlib.CustomGameRecvRemovedFromGroup)
	if netlib.NewReader(rem.Payload).UnsignedInt() != groupRemovedBanned {
		t.Fatal("expected GroupRemoved_Banned (1)")
	}

	guest.send(jn.Finish())
	fail := guest.expectType(netlib.CustomGameRecvJoinedFailed)
	fr := netlib.NewReader(fail.Payload)
	_ = fr.UnsignedInt()
	if !fr.Bool() || fr.String() == "" {
		t.Fatal("expected ban message in CUSTOM_GAME_RECV_JOINED_FAILED")
	}

	// Host demotes self to spectator and then leaves lobby.
	host.send(netlib.New(netlib.CustomGameDemoteBrawler).Finish())
	_ = host.expectType(netlib.CustomGameRecvDemoteBrawler)

	host.send(netlib.New(netlib.LeaveSpectateLobby).Finish())
	ls := host.expectType(netlib.RecvLeaveSpectateLobby)
	lr := netlib.NewReader(ls.Payload)
	if lr.UnsignedInt() != host.brawlhallaID || lr.Bool() {
		t.Fatal("unexpected RECV_LEAVE_SPECTATE_LOBBY payload")
	}
}

func TestBotsHandicapsStrikingAndLeaderTransfer(t *testing.T) {
	uAddr, _, _, _ := startTestStack(t)

	host := dialUserClient(t, uAddr, "Leader", "tok-leader")
	p2 := dialUserClient(t, uAddr, "Member", "tok-member")

	// Create room.
	cr := netlib.New(netlib.CustomGameCreate)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(0)
	cr.W.UnsignedInt(4)
	cr.W.Bool(false)
	cr.W.Bool(true)
	host.send(cr.Finish())
	roomID := netlib.NewReader(host.expectType(netlib.CustomGameRecvJoined).Payload).UnsignedInt()

	// Member joins.
	jn := netlib.New(netlib.CustomGameJoin)
	jn.W.UnsignedInt(roomID)
	jn.W.Bool(false)
	jn.W.Bool(false)
	p2.send(jn.Finish())
	_ = p2.expectType(netlib.CustomGameRecvJoined)
	_ = host.expectType(netlib.CustomGameAnnounceJoin)

	// Host adds a bot, changes its difficulty, then removes it.
	addBot := netlib.New(netlib.CustomGameAddGuest)
	addBot.W.Bool(true)
	addBot.W.UnsignedInt(2) // difficulty
	host.send(addBot.Finish())
	for _, c := range []*testClient{host, p2} {
		ab := c.expectType(netlib.CustomGameAnnounceJoin)
		abr := netlib.NewReader(ab.Payload)
		if !abr.Bool() || abr.UnsignedInt() != 2 {
			t.Fatal("expected bot announce with difficulty 2")
		}
	}

	chgDiff := netlib.New(netlib.CustomGameChangeBotDifficulty)
	chgDiff.W.UnsignedInt(0)
	chgDiff.W.UnsignedInt(4)
	host.send(chgDiff.Finish())
	for _, c := range []*testClient{host, p2} {
		bd := c.expectType(netlib.CustomGameRecvBotDifficulty)
		bdr := netlib.NewReader(bd.Payload)
		if bdr.UnsignedInt() != 0 || bdr.UnsignedInt() != 4 {
			t.Fatal("unexpected bot difficulty broadcast")
		}
	}

	remBot := netlib.New(netlib.CustomGameRemoveGuest)
	remBot.W.Bool(true)
	host.send(remBot.Finish())
	for _, c := range []*testClient{host, p2} {
		lv := c.expectType(netlib.CustomGameRecvLeave)
		if !netlib.NewReader(lv.Payload).Bool() {
			t.Fatal("expected bot leave broadcast")
		}
	}

	// Member unselects character and updates handicaps.
	unsel := netlib.New(netlib.CustomGameUnselectChar)
	unsel.W.Bool(false)
	unsel.W.UnsignedInt(0)
	unsel.W.Bool(true)
	p2.send(unsel.Finish())
	for _, c := range []*testClient{host, p2} {
		up := c.expectType(netlib.CustomGameRecvUnselectChar)
		ur := netlib.NewReader(up.Payload)
		if ur.Bool() || ur.UnsignedInt() != p2.brawlhallaID || ur.UnsignedInt() != 0 || !ur.Bool() {
			t.Fatal("unexpected unselect broadcast")
		}
	}

	hc := netlib.New(netlib.CustomGameChangeHandicaps)
	netlib.HandicapSettings{Enabled: true, StockOffset: 1, DamageDealt: 110, DamageTaken: 90}.WriteTo(&hc.W)
	hc.W.Bool(false)
	hc.W.UnsignedInt(p2.brawlhallaID)
	hc.W.UnsignedInt(0)
	host.send(hc.Finish())
	for _, c := range []*testClient{host, p2} {
		hp := c.expectType(netlib.CustomGameRecvChangeHandicaps)
		hr := netlib.NewReader(hp.Payload)
		if hr.Bool() || hr.UnsignedInt() != p2.brawlhallaID || hr.UnsignedInt() != 0 {
			t.Fatal("unexpected handicap header")
		}
		got := netlib.ReadHandicapSettings(hr)
		if !got.Enabled || got.StockOffset != 1 || got.DamageDealt != 110 || got.DamageTaken != 90 {
			t.Fatalf("unexpected handicap values: %+v", got)
		}
	}

	// Host enables striking mode, enters level select, strikes level 1, and both finish striking -> winner = 2.
	us := netlib.New(netlib.CustomGameUpdateSettings)
	us.W.UnsignedInt(0)
	us.W.UnsignedInt(0)
	us.W.UnsignedShort(0)
	netlib.DefaultGameSettings().WriteTo(&us.W)
	us.W.UnsignedInt(0)
	us.W.Byte(0)
	us.W.String("")
	us.W.UnsignedShort(levelSelectStriking)
	us.W.Bool(false)
	us.W.Bool(false)
	host.send(us.Finish())
	_ = host.expectType(netlib.CustomGameRecvSettings)
	_ = p2.expectType(netlib.CustomGameRecvSettings)

	host.send(netlib.New(netlib.EnterLevelSelect).Finish())
	_ = host.expectType(netlib.CustomGameRecvEnterLevelSelect)
	_ = p2.expectType(netlib.CustomGameRecvEnterLevelSelect)

	strike := netlib.New(netlib.LevelSelectChoice)
	strike.W.UnsignedInt(0)
	strike.W.UnsignedInt(1)
	strike.W.Bool(true)
	host.send(strike.Finish())
	_ = host.expectType(netlib.CustomGameRecvChoiceLevelSelect)
	_ = p2.expectType(netlib.CustomGameRecvChoiceLevelSelect)

	done := netlib.New(netlib.LevelSelectDoneStriking)
	done.W.UnsignedInt(0)
	host.send(done.Finish())
	_ = host.expectType(netlib.RecvLevelSelectDoneStriking)
	_ = p2.expectType(netlib.RecvLevelSelectDoneStriking)

	done2 := netlib.New(netlib.LevelSelectDoneStriking)
	done2.W.UnsignedInt(0)
	p2.send(done2.Finish())
	_ = host.expectType(netlib.RecvLevelSelectDoneStriking)
	_ = p2.expectType(netlib.RecvLevelSelectDoneStriking)

	win := host.expectType(netlib.RecvWinnerLevelSelect)
	if got := netlib.NewReader(win.Payload).UnsignedInt(); got != 2 {
		t.Fatalf("expected winner level 2 after striking level 1, got %d", got)
	}
	_ = p2.expectType(netlib.RecvWinnerLevelSelect)
	_ = host.expectType(netlib.GameserverReady)
	_ = p2.expectType(netlib.GameserverReady)

	// Host disconnects -> Member becomes new leader.
	_ = host.conn.Close()
	_ = p2.expectType(netlib.CustomGameRecvLeave)
	nl := p2.expectType(netlib.CustomGameRevNewLeader)
	if netlib.NewReader(nl.Payload).UnsignedInt() != p2.brawlhallaID {
		t.Fatal("expected leadership transfer to Member on disconnect")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
