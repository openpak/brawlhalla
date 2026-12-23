package main

// The user server: one TCP connection per signed-in player.
//
// Login, as the client drives it (LinkUpdater_obj, Game_obj::HandleFirstLogin,
// LoginManager_obj::CreateAuthPacket):
//
//	client  CLIENT_SERVER_TCP_HANDSHAKE (178)  String "Brawlhalla client to server protocol 1.0"
//	client  LOGIN_VERSION (30)                 UnsignedInt client version (10110 in 10.11), UnsignedInt
//	server  LOGIN_CHALLENGE (12000)            String challenge
//	client  LOGIN_AUTHENTICATE_SWITCH (131)    String, UnsignedInt n, n bytes: the Nintendo id
//	                                           token XORed with the challenge (GameUtil::EncryptString,
//	                                           key[(offset+i) % len(key)]), UnsignedInt 26, checksum info
//	server  BEGIN_LOBBY (2431)                 see lobby.go
//
// The challenge is one repeated character, so the XOR does not depend on the
// offset the client starts the key at.

import (
	"bufio"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"openpak/brawlhalla/netlib"
	"openpak/brawlhalla/redact"
)

const handshakeBanner = "Brawlhalla client to server protocol 1.0"

type server struct {
	ids   identityClient
	seq   atomic.Uint64
	game  *gameServer
	rooms *roomManager
}

func newServer(ids identityClient, gs *gameServer) *server {
	return &server{
		ids:   ids,
		game:  gs,
		rooms: newRoomManager(gs),
	}
}

type userConn struct {
	srv          *server
	c            net.Conn
	writeMu      sync.Mutex
	w            *bufio.Writer
	tag          string
	n            uint64
	challenge    byte // 0 until LOGIN_CHALLENGE went out
	version      uint32
	player       *player
	brawlhallaID uint32
}

func (u *userConn) playerName() string {
	if u.player != nil && u.player.Nickname != "" {
		return u.player.Nickname
	}
	return "Player"
}

func (s *server) serveUser(c net.Conn) {
	defer c.Close()
	u := &userConn{srv: s, c: c, w: bufio.NewWriter(c), n: s.seq.Add(1)}
	u.tag = redact.Tag(c.RemoteAddr().String())
	defer s.rooms.onDisconnect(u)
	log.Printf("[user %s] connected", u.tag)
	r := bufio.NewReader(c)
	for {
		c.SetReadDeadline(time.Now().Add(2 * time.Minute)) // the client pings every 10 s
		p, err := netlib.ReadPacket(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("[user %s] read: %s", u.tag, redact.Err(err))
			}
			log.Printf("[user %s] closed", u.tag)
			return
		}
		u.dump("in", p)
		if err := u.handle(p); err != nil {
			log.Printf("[user %s] packet %d: %v; closing", u.tag, p.Type, err)
			return
		}
	}
}

func (u *userConn) send(p *netlib.Packet) error {
	raw, err := p.Encode()
	if err != nil {
		return err
	}
	u.dump("out", p)
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	if _, err := u.w.Write(raw); err != nil {
		return err
	}
	return u.w.Flush()
}

func (u *userConn) sendAsync(p *netlib.Packet) error { return u.send(p) }

func (u *userConn) handle(p *netlib.Packet) error {
	r := netlib.NewReader(p.Payload)
	switch p.Type {
	case netlib.ClientServerTcpHandshake:
		if banner := r.String(); banner != handshakeBanner {
			return fmt.Errorf("unknown handshake %q", banner)
		}
		return nil
	case netlib.LoginVersion:
		u.version = r.UnsignedInt()
		extra := r.UnsignedInt()
		log.Printf("[user %s] client version %d (%d)", u.tag, u.version, extra)
		return u.sendChallenge()
	case netlib.LoginAuthenticateSwitch:
		return u.login(r)
	case netlib.ClientUserserverPing:
		return u.send(netlib.New(netlib.ClientUserserverPing).Finish())
	}
	if u.brawlhallaID == 0 {
		log.Printf("[user %s] unauthenticated packet %d (%d bytes)", u.tag, p.Type, len(p.Payload))
		return nil
	}
	switch p.Type {
	case netlib.CustomGameCreate:
		return u.srv.rooms.handleCustomGameCreate(u, r)
	case netlib.CustomGameJoin:
		return u.srv.rooms.handleCustomGameJoin(u, r, false)
	case netlib.RequestSpectate:
		return u.srv.rooms.handleCustomGameJoin(u, r, true)
	case netlib.CustomGameUpdateSettings:
		return u.srv.rooms.handleCustomGameUpdateSettings(u, r)
	case netlib.CustomGameSetCharacter:
		return u.srv.rooms.handleCustomGameSetCharacter(u, r)
	case netlib.CustomGameUnselectChar:
		return u.srv.rooms.handleCustomGameUnselectChar(u, r)
	case netlib.CustomGameSetTeam:
		return u.srv.rooms.handleCustomGameSetTeam(u, r)
	case netlib.CustomGameAddGuest:
		return u.srv.rooms.handleCustomGameAddGuest(u, r)
	case netlib.CustomGameRemoveGuest:
		return u.srv.rooms.handleCustomGameRemoveGuest(u, r)
	case netlib.CustomGameChangeBotDifficulty:
		return u.srv.rooms.handleCustomGameChangeBotDifficulty(u, r)
	case netlib.CustomGameChangeHandicaps:
		return u.srv.rooms.handleCustomGameChangeHandicaps(u, r)
	case netlib.CustomGameKick:
		return u.srv.rooms.handleCustomGameKick(u, r)
	case netlib.CustomGameBan:
		return u.srv.rooms.handleCustomGameBan(u, r)
	case netlib.CustomGameMakeNewLeader:
		return u.srv.rooms.handleCustomGameMakeNewLeader(u, r)
	case netlib.CustomGameDemoteBrawler:
		return u.srv.rooms.handleCustomGameDemote(u, r, false)
	case netlib.CustomGameDemoteForce:
		return u.srv.rooms.handleCustomGameDemote(u, r, true)
	case netlib.LeaveSpectateLobby:
		return u.srv.rooms.handleLeaveSpectateLobby(u)
	case netlib.CustomGameAskGameList:
		return u.srv.rooms.handleCustomGameAskGameList(u)
	case netlib.CustomGameExitScoreboard:
		return u.srv.rooms.handleCustomGameExitScoreboard(u)
	case netlib.CustomGameOpenSettingsMenu, netlib.CustomGameDecline:
		return nil
	case netlib.EnterLevelSelect:
		return u.srv.rooms.handleEnterLevelSelect(u)
	case netlib.ExitLevelSelect:
		return u.srv.rooms.handleExitLevelSelect(u)
	case netlib.LevelSelectChoice:
		return u.srv.rooms.handleLevelSelectChoice(u, r)
	case netlib.LevelSelectDoneStriking:
		return u.srv.rooms.handleLevelSelectDoneStriking(u, r)
	case netlib.MatchmakingJoin:
		return u.srv.rooms.handleMatchmakingJoin(u)
	case netlib.MatchmakingLeave:
		return u.srv.rooms.handleMatchmakingLeave(u)
	case netlib.MatchmakingForceStart:
		return u.srv.rooms.handleMatchmakingForceStart(u)
	}
	log.Printf("[user %s] unhandled packet %d (%d bytes)", u.tag, p.Type, len(p.Payload))
	return nil
}

func (u *userConn) sendChallenge() error {
	var b [1]byte
	rand.Read(b[:])
	u.challenge = 'A' + b[0]%26
	key := make([]byte, 32)
	for i := range key {
		key[i] = u.challenge
	}
	pk := netlib.New(netlib.LoginChallenge)
	pk.W.String(string(key))
	return u.send(pk.Finish())
}

func (u *userConn) login(r *netlib.Reader) error {
	first := r.String()
	n := r.UnsignedInt()
	if n > 8192 {
		return fmt.Errorf("token of %d bytes", n)
	}
	tok := r.Raw(int(n))
	for i := range tok {
		tok[i] ^= u.challenge
	}
	after := r.UnsignedInt()
	if r.Err() != nil {
		return r.Err()
	}
	log.Printf("[user %s] switch login: first string %d bytes, token %d bytes, then %d, %d bits of checksum info",
		u.tag, len(first), len(tok), after, r.Remaining())
	var p *player
	var err error
	if *devTrust {
		p = &player{PID: devPID(tok), Nickname: first}
	} else {
		p, err = u.srv.ids.byIDToken(string(tok))
	}
	if err != nil {
		log.Printf("[user %s] login refused: %s", u.tag, redact.Err(err))
		return u.send(netlib.New(netlib.SwitchNoAuth).Finish())
	}
	u.player = p
	state := newLobbyState(p)
	u.brawlhallaID = state.BrawlhallaID
	log.Printf("[user %s] signed in as %s", u.tag, redact.Tag(p.PID))
	return u.send(beginLobby(state))
}

// dump writes a packet to -dump-dir (development only). The login packet carries
// the console's token and is never written.
func (u *userConn) dump(dir string, p *netlib.Packet) {
	if *dumpDir == "" || p.Type == netlib.LoginAuthenticateSwitch {
		return
	}
	name := fmt.Sprintf("%d-%s-%d-%s.bin", u.n, time.Now().Format("150405.000"), p.Type, dir)
	os.WriteFile(filepath.Join(*dumpDir, name), p.Payload, 0o600)
}

// devPID stands in for nx-baas when -dev-trust-tokens is set: a stable id per token.
func devPID(tok []byte) uint64 {
	var h uint64 = 14695981039346656037
	for _, b := range tok {
		h = (h ^ uint64(b)) * 1099511628211
	}
	return h
}
