# Brawlhalla wire protocol (Switch 10.11)

Read out of the Switch client's own executable. The client's names (`PKTTYPE_*`, the
`LinkUpdater` read/write handlers, `Game_obj`, `UDPConnection_obj`) are kept so every
field here can be verified against the client again.

## Packets on TCP

```
u16 type      big-endian; bit 15 set means a u32 sender follows
[u32 sender]  only for GAMESERVER_LOGIN (10400), GAMESERVER_LOGIN_REJOIN (10405), CONNECT_SPECTATE (10202)
u16 length    payload bytes
payload       a bitstream
```

Packet type ranges: `NetLibConst` control packets 10-12, client to user server 30-194,
user server to client 2401-2954, spectate 10100-10202, game server to client 10300-10316,
client to game server 10400-10423, login 12000-12002, ping 12100. The full list is in
`netlib/types.go` and `netlib/udp.go`.

## Bitstream

Bits are written most significant first. A value that starts on a byte boundary therefore reads
like big-endian.

| Field | Encoding |
| --- | --- |
| Bool | 1 bit |
| Byte | 8 bits |
| Bits(n) | n raw bits, MSB first |
| UnsignedInt | 4-bit code c, then 2(c+1) bits: the bit length rounded up to even, at least 2 |
| Int | sign bit, then the magnitude as UnsignedInt |
| UnsignedShort | 3-bit code, then 2(c+1) bits |
| Short | sign bit, then the magnitude as UnsignedShort |
| UnsignedInt64 | 5-bit code, then 2(c+1) bits |
| Float | 32 IEEE 754 bits |
| String | 16-bit length, then the bytes, with no terminator |

## User-server login

| Direction | Packet | Fields |
| --- | --- | --- |
| client | CLIENT_SERVER_TCP_HANDSHAKE (178) | String `Brawlhalla client to server protocol 1.0` |
| client | LOGIN_VERSION (30) | UnsignedInt version (10110), UnsignedInt |
| server | LOGIN_CHALLENGE (12000) | String challenge |
| client | LOGIN_AUTHENTICATE_SWITCH (131) | String, UnsignedInt n, n bytes, UnsignedInt 26, checksum info |
| server | BEGIN_LOBBY (2431), or SWITCH_NO_AUTH (12002) | profile, region flags, playlists, history, store prefs, season; field order in `cmd/brawlhallad/lobby.go` |
| client | CLIENT_USERSERVER_PING (12100) | every 10 s; the server answers with the same type |

In the login packet, the n bytes are the console's Nintendo id token XORed with the challenge:
byte i uses `key[(offset + i) % len(key)]`. The server sends a challenge made of one repeated
character, so the starting offset does not matter.

## Addresses

The client picks its user server from a small table of IPv4 addresses compiled into it, on TCP port
23001 or 23002. The only override is a command-line flag that a console never has, so OpenPak
redirects the address itself (a signed `ip_redirects` rule). The game server's address arrives in
GAMESERVER_READY (2434).

## BEGIN_LOBBY

Read by `LinkUpdater::ReadBeginLobby`. Lists are bool-prefixed (true, item, ..., false).
The packet carries one bool per entry of the client's region table, which the client loads from
its own data files, so the server has to send exactly that many (`-regions`, 9 by default).
The client divides by (level-end XP - level-start XP), so the two must differ, and an age byte
of 0 can open the age prompt. The full order is in `cmd/brawlhallad/lobby.go`.

## Shared structures

### GameSettings (`GameSettings::ReadFromPacket` / `WriteToPacket`)

15 consecutive `UnsignedInt` values:
1. `Flags` (bit 0 = teams enabled)
2. `MaxPlayers`
3. `Duration` (seconds)
4. `RoundDuration`
5. `StartingLives`
6. `ScoringTypeID`
7. `ScoreToWin`
8. `GameSpeed`
9. `DamageRatio`
10. `LevelSetID`
11. `Field38`
12. `Field3C`
13. `Field40`
14. `Field44`
15. `Variation`

### HandicapSettings (`HandicapSettings::ReadHandicapSettingsFromPacket`)

`Bool enabled`; if true: `UnsignedShort stockOffset`, `UnsignedInt damageDealt`, `UnsignedInt damageTaken`.

### ReadSettings (`LinkUpdater::ReadSettings`)

1. `UnsignedInt playlistID` (`0` = custom room, non-zero = matchmaking playlist)
2. `UnsignedInt customGameTypeID`
3. If `playlistID == 0`: `UnsignedShort extraMode`, `GameSettings`
4. `UnsignedInt privacyFlags`
5. `Byte privacyByte`
6. `UnsignedShort levelSelectMode` (0 = voting, 1 = striking, 2 = snake striking, 3 = tournament striking, 4 = random)
7. `Bool field98`
8. `Bool handicapsEnabled`

Note: `CUSTOM_GAME_UPDATE_SETTINGS` (37, client to server) inserts `String description` between
`privacyByte` and `levelSelectMode`; `ReadSettings` (server to client in 2445 and 2448) does not.

### ReadPlayerInfo (`LinkUpdater::ReadPlayerInfo`)

1. `Bool isBot`, `UnsignedInt id` (BrawlhallaID if human, botIndex if bot)
2. If `!isBot`: `String name`, `String clanName`, `UnsignedInt clanTier`, `UnsignedInt platformID` (Switch = `3`),
   `UnsignedInt subPlatformID`, `String platformUserID`, `UnsignedInt guestIndex`, `UnsignedInt inputIndex`
3. Common fields: `UnsignedInt team`, `UnsignedInt locked`, `UnsignedInt colorID`, `UnsignedInt spawnBotID`,
   `UnsignedInt companionID`, `UnsignedInt emitterGroupID`, `UnsignedShort avatarID`, `UnsignedInt podiumID`,
   `UnsignedShort monikerID`, `Bool flag`
4. `UnsignedInt heroCount`, followed by `heroCount` entries of:
   `Bool isRandom`, `Bool isBaseHero`, `UnsignedInt heroID`, `UnsignedInt costumeID`,
   `UnsignedInt runeIndex`, `UnsignedInt weaponSkins`, `UnsignedInt heroLevel`, `UnsignedInt xpPercent`

### ReadGroupHeroData (`LinkUpdater::ReadGroupHeroData`)

`UnsignedInt heroCount`, then a bool-prefixed list of:
`UnsignedInt userID`, `UnsignedInt inputIndex`, `UnsignedInt colorID`, followed by `heroCount` entries of
(`Bool isRandom`, `UnsignedInt heroID`, `UnsignedInt costumeID`, `UnsignedInt runeIndex`, `UnsignedInt weaponSkins`).

## Custom rooms (user server)

| Direction | Packet | Fields |
| --- | --- | --- |
| client | CUSTOM_GAME_CREATE (33) | `UnsignedInt privacy`, `UnsignedInt playlistID`, `UnsignedInt customGameTypeID`, `UnsignedInt regionOrMax`, `Bool privateFlag`, `Bool flag2` |
| client | CUSTOM_GAME_JOIN (38) / REQUEST_SPECTATE (72) | `UnsignedInt roomID`, `Bool flag1`, `Bool flag2` |
| server | CUSTOM_GAME_RECV_JOINED (2445) | `UnsignedInt roomID`, `UnsignedInt regionID`, `ReadSettings`, `Bool`, `UnsignedInt leaderID`, `Bool isSpectator`, `Bool`, `Bool`, `UnsignedInt`, `String description`, `Bool`, bool-list (`ReadPlayerInfo` + optional `HandicapSettings`), bool-list bots (`UnsignedInt difficulty`, `Bool hasHero`; if false: `UnsignedInt team`, `UnsignedInt locked`; else `ReadPlayerInfo`; + optional `HandicapSettings`), bool-list pending (`UnsignedInt userID`, `UnsignedInt guestIdx`, `String name`, `UnsignedInt platformID`), bool-list spectators (`UnsignedInt userID`, `UnsignedInt platformID`, `String name`, `String platformUserID`) |
| server | CUSTOM_GAME_RECV_JOINED_FAILED (2446) | `UnsignedInt inputIndex`, `Bool hasMsg`, [`String msg`] |
| server | CUSTOM_GAME_RECV_JOINED_FULL (2447) | `UnsignedInt roomID` |
| server | CUSTOM_GAME_ANNOUNCE_JOIN (2449) | `Bool isBot`; if true: `UnsignedInt difficulty`, `UnsignedInt team`, `UnsignedInt locked`; else: `ReadPlayerInfo`, `Bool promotedFromSpectator` |
| client | CUSTOM_GAME_UPDATE_SETTINGS (37) | `UnsignedInt playlistID`, `UnsignedInt customGameTypeID`, [if playlistID==0: `UnsignedShort`, `GameSettings`], `UnsignedInt privacyFlags`, `Byte privacyByte`, `String description`, `UnsignedShort levelSelectMode`, `Bool`, `Bool handicapsEnabled` |
| server | CUSTOM_GAME_RECV_SETTINGS (2448) | `ReadSettings` |
| client | CUSTOM_GAME_SET_CHARACTER (41) | `Bool isBot`, `UnsignedInt inputOrBotIdx`, `UnsignedInt colorID`, `Bool locked`, `UnsignedInt spawnBotID`, `UnsignedInt companionID`, `UnsignedInt emitterGroupID`, `UnsignedInt heroCount`, `heroCount * (Bool isRandom, Bool isBaseHero, UnsignedInt heroID, UnsignedInt costumeID, UnsignedInt runeIndex, UnsignedInt weaponSkins)` |
| server | CUSTOM_GAME_RECV_CHARACTER (2437) | `ReadPlayerInfo`, `Bool clearPending` |
| client | CUSTOM_GAME_UNSELECT_CHAR (43) | `Bool isBot`, `UnsignedInt inputOrBotIdx`, `Bool flag` |
| server | CUSTOM_GAME_RECV_UNSELECT_CHAR (2454) | `Bool isBot`, [if !isBot: `UnsignedInt userID`], `UnsignedInt inputOrBotIdx`, `Bool releaseFlag`, `Bool flag2` |
| client | CUSTOM_GAME_SET_TEAM (42) | `Bool isBot`, [if !isBot: `UnsignedInt userID`, `UnsignedInt inputIdx`; else: `UnsignedInt botIdx`], `UnsignedInt team` |
| server | CUSTOM_GAME_RECV_TEAM (2438) | `Bool isBot`, `UnsignedInt userOrBotIdx`, `UnsignedInt team`, [if !isBot: `UnsignedInt inputIdx`] |
| client | CUSTOM_GAME_ADD_GUEST (44) | `Bool isBot`, `UnsignedInt difficultyOrInputIdx` |
| client | CUSTOM_GAME_REMOVE_GUEST (45) | `Bool isBot`, [if !isBot: `UnsignedInt inputIdx`] |
| client | CUSTOM_GAME_CHANGE_BOT_DIFFICULTY (46) | `UnsignedInt botIdx`, `UnsignedInt difficulty` |
| server | CUSTOM_GAME_RECV_BOT_DIFFICULTY (2461) | `UnsignedInt botIdx`, `UnsignedInt difficulty` |
| client | CUSTOM_GAME_CHANGE_HANDICAPS (163) | `HandicapSettings`, `Bool isBot`, `UnsignedInt targetID`, `UnsignedInt inputOrLen` |
| server | CUSTOM_GAME_RECV_CHANGE_HANDICAPS (2544) | `Bool isBot`, `UnsignedInt targetID`, [if !isBot: `UnsignedInt inputIdx`], `HandicapSettings` |
| client | CUSTOM_GAME_KICK (39) | `UnsignedInt targetUserID`, `UnsignedInt inputIdx` |
| client | CUSTOM_GAME_BAN (40) | `UnsignedInt targetUserID` |
| server | CUSTOM_GAME_RECV_REMOVED_FROM_GROUP (2453) | `UnsignedInt reason` (`1` = banned, `2` = kicked, `3` = playlist missing), `UnsignedInt extra` |
| server | CUSTOM_GAME_RECV_LEAVE (2444) | `Bool isBot`; if !isBot: `UnsignedInt userID`, `UnsignedInt inputIdx`, `Bool silent` |
| client | CUSTOM_GAME_MAKE_NEW_LEADER (82) | `UnsignedInt newLeaderUserID` |
| server | CUSTOM_GAME_REV_NEW_LEADER (2455) | `UnsignedInt newLeaderUserID`, `UnsignedInt location` |
| client | CUSTOM_GAME_DEMOTE_BRAWLER (81) / DEMOTE_FORCE (93) | empty (81), or `UnsignedInt userID`, `UnsignedInt inputIdx` (93) |
| server | CUSTOM_GAME_RECV_DEMOTE_BRAWLER (2409) | empty |
| client | LEAVE_SPECTATE_LOBBY (79) | empty |
| server | RECV_LEAVE_SPECTATE_LOBBY (2412) | `UnsignedInt userID`, `Bool stayInLobby` |
| client | CUSTOM_GAME_ASK_GAME_LIST (94) | empty |
| server | RECEIVE_ROOMLIST (2480) | bool-list of public rooms (`4 * UnsignedInt`, `2 * String`, `UnsignedInt`, `String`, `3 * UnsignedInt`, `Bool hasPassword`, `UnsignedShort levelSelectMode`, `GameSettings`, two bool-lists of `UnsignedInt`, `Bool handicapsEnabled`) |
| client | CUSTOM_GAME_EXIT_SCOREBOARD (85) | empty |
| server | CUSTOM_GAME_EXIT_SCOREBOARD_RESPONSE (2402) | empty |

## Level select & matchmaking (user server)

| Direction | Packet | Fields |
| --- | --- | --- |
| client | ENTER_LEVEL_SELECT (55) | empty |
| server | CUSTOM_GAME_RECV_ENTER_LEVEL_SELECT (2460) | `Bool ok`; if ok: `ReadGroupHeroData` |
| client | EXIT_LEVEL_SELECT (56) | empty |
| server | RECV_LEAVE_LEVEL_SELECT (2423) | empty |
| client | LEVEL_SELECT_CHOICE (57) | `UnsignedInt inputIdx`, `UnsignedInt levelID`, `Bool isStrike` |
| server | CUSTOM_GAME_RECV_CHOICE_LEVEL_SELECT (2459) | `Bool isStrike`, `UnsignedInt userID`, `UnsignedInt inputIdx`, `UnsignedInt levelID`, `Bool`, `UnsignedShort`, `Bool` |
| client | LEVEL_SELECT_DONE_STRIKING (58) | `UnsignedInt inputIdx` |
| server | RECV_LEVEL_SELECT_DONE_STRIKING (2425) | `UnsignedInt userID`, `UnsignedInt inputIdx` |
| server | RECV_WINNER_LEVEL_SELECT (2424) | `UnsignedInt levelID`, `UnsignedInt winnerUserID`, `UnsignedInt winnerInputIdx` |
| client | MATCHMAKING_JOIN (31) | empty |
| server | MATCHMAKING_RECV_JOIN (2472) | `Bool joined`; if joined (for brawler): `ReadGroupHeroData` |
| client | MATCHMAKING_LEAVE (32) | empty |
| server | MATCHMAKING_RECEIVE_LEAVE_QUEUE (2428) | `Bool silentHide` |
| client | MATCHMAKING_FORCE_START (48) | empty |
| server | MATCHMAKING_ANNOUNCE_PLAYERS (2435) | `Bool inQueue`, `Bool showWaiting` |
| server | COUNTDOWN_START (2436) | `UnsignedInt seconds`, `String status` |
| server | GAMESERVER_READY (2434) | `UnsignedInt userID`, `UnsignedInt levelID`, `String authToken`, `String host`, `UnsignedInt tcpPort`, `UnsignedShort udpPort`, `Bool isRejoin` |

## Game server (TCP + UDP input relay)

After `GAMESERVER_READY` (2434), `Game::ConnectToGameServer` opens both a UDP socket (`udpPort`)
and a TCP connection (`tcpPort`) to `host`.

### UDP datagram framing (`UDPConnection`)

All framing integers are big-endian.

Client to game server:
```
u32 userID
u16 secretKey      from WELCOME
u8  isIndexed      0 = single unindexed packet, 1 = indexed batch
[if isIndexed == 1: u16 firstIndex, u16 count]
count * (u16 type, u16 length, payload)
```

Game server to client:
```
u8  isIndexed      0 = single unindexed packet, 1 = indexed batch
[if isIndexed == 1: u16 firstIndex, u16 count]
count * (u16 type, u16 length, payload)
```

Indexed deliveries are acknowledged in both directions using packet type `10`
(`NetLibConst::PKTTYPE_LAST_UDP_INDEX_RECV`) carrying `UnsignedShort(lastReceivedIndex)` inside
an unindexed UDP datagram.

### TCP indexed framing (`TCP_INDEXED_PACKET` 10316)

Used when UDP is unavailable or congested (`UDPConnection::AppendTcpIndexedPacket` / `ParseTcpIndexedPacket`):
```
u16 lastAckIndex   big-endian ACK of peer's indexed packets
[u16 firstIndex, u16 count, count * (u16 type, u16 length, payload)]
```

### Game server packets

| Direction | Packet | Fields |
| --- | --- | --- |
| client (TCP, `HasSender`) | GAMESERVER_LOGIN (10400) | `UnsignedInt userID`, `String authToken` |
| server (TCP) | WELCOME (10310) / WELCOME_REJOIN (10306) | `UnsignedInt numParticipants`, `UnsignedInt seed`, `UnsignedShort udpSecretKey`, `UnsignedInt onlineMode` (1=matchmaking, 4=custom), `UnsignedInt unused`, `UnsignedInt playlistID`, `UnsignedInt heroesPerPlayer`, `UnsignedInt matchID`, `UnsignedInt regionID`, `UnsignedInt serverID`, `Bool hasHandicaps`, `GameSettings`, then bool-list of entities (personalized per recipient: `isLocal` is true for the recipient's own human entity; see `cmd/brawlhallad/gameserver.go` for exact field order) |
| client (TCP) | ENT_READY_TO_START (10409) | empty |
| server (TCP) | GAME_TIMER (10313) | `Bool startOnlinePlay`, `UnsignedInt serverTimeMS` |
| client (UDP/TCP) | PLAYER_INPUT (10407) | `Bits(4) entID`, `UnsignedInt timestamp`, `Bits(14) inputState` |
| server (UDP/TCP) | PLAYER_INPUT_BUNDLE (10309) | `UnsignedInt serverTimeMS`, `UnsignedInt count`, `count * (Bits(4) entID, UnsignedInt timestamp, Bits(14) inputState)` |
| both (UDP/TCP) | PLAYER_INPUT_NO_OP (10408) | `UnsignedInt clientTime`, `UnsignedInt seq` (echoed for lag measurement) |
| server (TCP/UDP) | INPUT_EXPIRED (10308) | `UnsignedInt entID`, `UnsignedInt oldTime`, `UnsignedInt newTime` |
| server (TCP) | ENT_DISCONNECTED (10303) | `UnsignedInt entID`, `UnsignedInt serverTimeMS` |
| server (TCP) | ENT_RECONNECTED (10302) | `UnsignedInt entID` |
| client (TCP) | CLIENT_TO_SERVER_WIN_STATE (10402) | `UnsignedInt time`, `Bool finished`, `UnsignedInt syncVal`, `GameSettings`, bool-list of (`UnsignedInt entID`, `UnsignedInt score`, `UnsignedInt lives`, `Float damage`) |
| server (TCP) | GAME_TO_CLIENT_MAP_WIN_STATE (10312) | bool-list of (`UnsignedInt entID`, `UnsignedInt userID`, `String name`, `String clanName`, `UnsignedShort place`, `UnsignedInt score`, `UnsignedShort kos`, `Bool disconnected`) |
| client (TCP) | EXIT_GAMESERVER (10401) | empty |
| server (TCP) | SEND_USER_LOBBY (10311) | `Bool closeCustomGame`, `String token` |
| server (TCP) | REJOIN_FAILED (10300) | `Bool endMatch` |
