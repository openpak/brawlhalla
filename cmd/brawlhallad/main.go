// Command brawlhallad serves Brawlhalla's own online stack for the Switch build
// (0100C6800B934000, update 10.11).
//
// The game reaches three Blue Mammoth servers, all over its own packet format
// (package netlib):
//
//	user server   TCP. Login, lobby, profile and inventory, matchmaking, custom
//	              rooms. The game dials it by a hard-coded IPv4 address (ports
//	              23001/23002), so consoles are sent here by a signed ip
//	              redirect, not by DNS.
//	game server   UDP with a TCP fallback. A match's input relay. Its address
//	              comes from the user server (GAMESERVER_READY), so it is ours
//	              as soon as the user server is.
//	spectate      the same, for spectators (not served yet).
//
// The wire contract was read out of the Switch build's own executable (its
// symbols are intact), not guessed; docs/protocol.md lists it, and an
// unhandled packet is logged by type and size, because the packet the client
// sends next is the specification for the next handler.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
)

var (
	userAddr    = flag.String("user-addr", ":22690", "user server TCP listen address")
	gameAddr    = flag.String("game-addr", ":22691", "game server TCP+UDP listen address")
	gameHost    = flag.String("game-host", "127.0.0.1", "public game server IPv4/host sent in GAMESERVER_READY")
	gameTCPPort = flag.Uint("game-tcp-port", 0, "advertised game server TCP port (defaults to -game-addr port)")
	gameUDPPort = flag.Uint("game-udp-port", 0, "advertised game server UDP port (defaults to -game-addr port)")
	healthAddr  = flag.String("health-addr", ":22692", "health listen address")
	dumpDir     = flag.String("dump-dir", "", "development only: write every packet but the login's to this directory")
	devTrust    = flag.Bool("dev-trust-tokens", false, "development only: accept any login token without asking nx-baas")
)

func main() {
	flag.Parse()

	gs := newGameServer(*gameHost, uint32(*gameTCPPort), uint16(*gameUDPPort))
	if *gameAddr != "" {
		gameTCPLn, err := net.Listen("tcp", *gameAddr)
		if err != nil {
			log.Fatal(err)
		}
		udpAddr, err := net.ResolveUDPAddr("udp", *gameAddr)
		if err != nil {
			log.Fatal(err)
		}
		gameUDPConn, err := net.ListenUDP("udp", udpAddr)
		if err != nil {
			log.Fatal(err)
		}
		advTCP := uint32(*gameTCPPort)
		if advTCP == 0 {
			advTCP = uint32(gameTCPLn.Addr().(*net.TCPAddr).Port)
		}
		advUDP := uint16(*gameUDPPort)
		if advUDP == 0 {
			advUDP = uint16(gameUDPConn.LocalAddr().(*net.UDPAddr).Port)
		}
		gs.setAdvertiseAddr(*gameHost, advTCP, advUDP)
		log.Printf("[brawlhalla] game server TCP+UDP on %s (advertised %s:%d/%d)", *gameAddr, *gameHost, advTCP, advUDP)

		go gs.serveUDP(gameUDPConn)
		go func() {
			for {
				c, err := gameTCPLn.Accept()
				if err != nil {
					log.Printf("[brawlhalla] game accept: %v", err)
					continue
				}
				go gs.serveTCP(c)
			}
		}()
	}

	srv := newServer(newIdentityClient(), gs)

	go func() {
		h := http.NewServeMux()
		h.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"status":"ok"}`))
		})
		log.Printf("[brawlhalla] health on %s", *healthAddr)
		log.Fatal(http.ListenAndServe(*healthAddr, h))
	}()

	ln, err := net.Listen("tcp", *userAddr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("[brawlhalla] user server on %s", *userAddr)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Printf("[brawlhalla] accept: %v", err)
			continue
		}
		go srv.serveUser(c)
	}
}
