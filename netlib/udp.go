package netlib

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// NetLibConst packet types (NetLibConst_obj::__boot).
const (
	LastUdpIndexRecv          uint16 = 10
	KeyExchangeServerToClient uint16 = 11
	KeyExchangeClientToServer uint16 = 12
)

// ErrMalformedFrame is returned when a UDP or TCP-indexed datagram cannot be parsed.
var ErrMalformedFrame = errors.New("netlib: malformed indexed frame")

// UDPClientDatagram is a client-to-game-server UDP datagram
// (UDPConnection_obj::WriteHeaderToByteArray / FlushSocketQueue / SendPacket).
//
// Wire layout (all integers big-endian):
//
//	u32 userID
//	u16 secretKey
//	u8  isIndexed (0 or 1)
//	if isIndexed == 0:
//	    u16 type, u16 len, payload
//	if isIndexed == 1:
//	    u16 firstIndex, u16 count, count * (u16 type, u16 len, payload)
type UDPClientDatagram struct {
	UserID     uint32
	SecretKey  uint16
	IsIndexed  bool
	FirstIndex uint16
	Packets    []*Packet
}

// DecodeUDPClientDatagram parses a client-to-game-server UDP datagram.
func DecodeUDPClientDatagram(data []byte) (*UDPClientDatagram, error) {
	if len(data) < 7 {
		return nil, ErrMalformedFrame
	}
	d := &UDPClientDatagram{
		UserID:    binary.BigEndian.Uint32(data[0:4]),
		SecretKey: binary.BigEndian.Uint16(data[4:6]),
		IsIndexed: data[6] != 0,
	}
	off := 7
	var count int
	if d.IsIndexed {
		if len(data) < off+4 {
			return nil, ErrMalformedFrame
		}
		d.FirstIndex = binary.BigEndian.Uint16(data[off : off+2])
		count = int(binary.BigEndian.Uint16(data[off+2 : off+4]))
		off += 4
	} else {
		count = 1
	}
	pkts, err := decodeInnerPackets(data[off:], count)
	if err != nil {
		return nil, err
	}
	d.Packets = pkts
	return d, nil
}

// Encode serializes a client-to-game-server UDP datagram.
func (d *UDPClientDatagram) Encode() ([]byte, error) {
	out := make([]byte, 0, 32)
	out = binary.BigEndian.AppendUint32(out, d.UserID)
	out = binary.BigEndian.AppendUint16(out, d.SecretKey)
	if d.IsIndexed {
		out = append(out, 1)
		out = binary.BigEndian.AppendUint16(out, d.FirstIndex)
		out = binary.BigEndian.AppendUint16(out, uint16(len(d.Packets)))
	} else {
		if len(d.Packets) != 1 {
			return nil, fmt.Errorf("netlib: unindexed UDP datagram requires 1 packet, got %d", len(d.Packets))
		}
		out = append(out, 0)
	}
	return appendInnerPackets(out, d.Packets)
}

// UDPServerDatagram is a game-server-to-client UDP datagram
// (UDPConnection_obj::ParseIndexedPacket with isUDP=true).
//
// Wire layout (all integers big-endian):
//
//	u8 isIndexed (0 or 1)
//	if isIndexed == 0:
//	    u16 type, u16 len, payload
//	if isIndexed == 1:
//	    u16 firstIndex, u16 count, count * (u16 type, u16 len, payload)
type UDPServerDatagram struct {
	IsIndexed  bool
	FirstIndex uint16
	Packets    []*Packet
}

// DecodeUDPServerDatagram parses a game-server-to-client UDP datagram.
func DecodeUDPServerDatagram(data []byte) (*UDPServerDatagram, error) {
	if len(data) < 1 {
		return nil, ErrMalformedFrame
	}
	d := &UDPServerDatagram{IsIndexed: data[0] != 0}
	off := 1
	var count int
	if d.IsIndexed {
		if len(data) < off+4 {
			return nil, ErrMalformedFrame
		}
		d.FirstIndex = binary.BigEndian.Uint16(data[off : off+2])
		count = int(binary.BigEndian.Uint16(data[off+2 : off+4]))
		off += 4
	} else {
		count = 1
	}
	pkts, err := decodeInnerPackets(data[off:], count)
	if err != nil {
		return nil, err
	}
	d.Packets = pkts
	return d, nil
}

// Encode serializes a game-server-to-client UDP datagram.
func (d *UDPServerDatagram) Encode() ([]byte, error) {
	out := make([]byte, 0, 32)
	if d.IsIndexed {
		out = append(out, 1)
		out = binary.BigEndian.AppendUint16(out, d.FirstIndex)
		out = binary.BigEndian.AppendUint16(out, uint16(len(d.Packets)))
	} else {
		if len(d.Packets) != 1 {
			return nil, fmt.Errorf("netlib: unindexed UDP server datagram requires 1 packet, got %d", len(d.Packets))
		}
		out = append(out, 0)
	}
	return appendInnerPackets(out, d.Packets)
}

// TCPIndexedPayload is the payload of TCP_INDEXED_PACKET (10316) in both directions
// (UDPConnection_obj::AppendTcpIndexedPacket / ParseTcpIndexedPacket).
//
// Wire layout (big-endian):
//
//	u16 lastAckIndex
//	[u16 firstIndex, u16 count, count * (u16 type, u16 len, payload)]
type TCPIndexedPayload struct {
	LastAckIndex uint16
	FirstIndex   uint16
	Packets      []*Packet
}

// DecodeTCPIndexedPayload parses the payload of a TCP_INDEXED_PACKET (10316).
func DecodeTCPIndexedPayload(data []byte) (*TCPIndexedPayload, error) {
	if len(data) < 2 {
		return nil, ErrMalformedFrame
	}
	p := &TCPIndexedPayload{
		LastAckIndex: binary.BigEndian.Uint16(data[0:2]),
	}
	if len(data) < 6 {
		return p, nil
	}
	p.FirstIndex = binary.BigEndian.Uint16(data[2:4])
	count := int(binary.BigEndian.Uint16(data[4:6]))
	pkts, err := decodeInnerPackets(data[6:], count)
	if err != nil {
		return nil, err
	}
	p.Packets = pkts
	return p, nil
}

// Encode serializes a TCP_INDEXED_PACKET payload.
func (p *TCPIndexedPayload) Encode() ([]byte, error) {
	out := make([]byte, 0, 16)
	out = binary.BigEndian.AppendUint16(out, p.LastAckIndex)
	if len(p.Packets) == 0 {
		return out, nil
	}
	out = binary.BigEndian.AppendUint16(out, p.FirstIndex)
	out = binary.BigEndian.AppendUint16(out, uint16(len(p.Packets)))
	return appendInnerPackets(out, p.Packets)
}

func decodeInnerPackets(data []byte, count int) ([]*Packet, error) {
	pkts := make([]*Packet, 0, count)
	off := 0
	for i := 0; i < count; i++ {
		if len(data)-off < 4 {
			return nil, ErrMalformedFrame
		}
		typ := binary.BigEndian.Uint16(data[off : off+2])
		plen := int(binary.BigEndian.Uint16(data[off+2 : off+4]))
		off += 4
		if len(data)-off < plen {
			return nil, ErrMalformedFrame
		}
		payload := make([]byte, plen)
		copy(payload, data[off:off+plen])
		off += plen
		pkts = append(pkts, &Packet{Type: typ, Payload: payload})
	}
	return pkts, nil
}

func appendInnerPackets(out []byte, pkts []*Packet) ([]byte, error) {
	for _, pk := range pkts {
		if len(pk.Payload) > MaxPayload {
			return nil, fmt.Errorf("netlib: inner packet %d payload is %d bytes", pk.Type, len(pk.Payload))
		}
		out = binary.BigEndian.AppendUint16(out, pk.Type)
		out = binary.BigEndian.AppendUint16(out, uint16(len(pk.Payload)))
		out = append(out, pk.Payload...)
	}
	return out, nil
}

// GameSettings matches GameSettings_obj::ReadFromPacket / WriteToPacket:
// 15 packed UnsignedInt fields in fixed order.
type GameSettings struct {
	Flags         uint32 // bit 0: teams enabled
	MaxPlayers    uint32
	Duration      uint32 // match duration in seconds
	RoundDuration uint32
	StartingLives uint32
	ScoringTypeID uint32 // 1 = Stock, 2 = Timed, etc.
	ScoreToWin    uint32
	GameSpeed     uint32 // percentage (100 = normal)
	DamageRatio   uint32 // percentage (100 = normal)
	LevelSetID    uint32
	Field38       uint32
	Field3C       uint32
	Field40       uint32
	Field44       uint32
	Variation     uint32
}

// DefaultGameSettings returns standard 4-player, 3-stock, 8-minute custom match settings.
func DefaultGameSettings() GameSettings {
	return GameSettings{
		Flags:         0,
		MaxPlayers:    4,
		Duration:      480,
		RoundDuration: 0,
		StartingLives: 3,
		ScoringTypeID: 1,
		ScoreToWin:    0,
		GameSpeed:     100,
		DamageRatio:   100,
		LevelSetID:    1,
	}
}

// WriteTo writes all 15 GameSettings fields to w.
func (g GameSettings) WriteTo(w *Writer) {
	w.UnsignedInt(g.Flags)
	w.UnsignedInt(g.MaxPlayers)
	w.UnsignedInt(g.Duration)
	w.UnsignedInt(g.RoundDuration)
	w.UnsignedInt(g.StartingLives)
	w.UnsignedInt(g.ScoringTypeID)
	w.UnsignedInt(g.ScoreToWin)
	w.UnsignedInt(g.GameSpeed)
	w.UnsignedInt(g.DamageRatio)
	w.UnsignedInt(g.LevelSetID)
	w.UnsignedInt(g.Field38)
	w.UnsignedInt(g.Field3C)
	w.UnsignedInt(g.Field40)
	w.UnsignedInt(g.Field44)
	w.UnsignedInt(g.Variation)
}

// ReadGameSettings reads all 15 GameSettings fields from r.
func ReadGameSettings(r *Reader) GameSettings {
	return GameSettings{
		Flags:         r.UnsignedInt(),
		MaxPlayers:    r.UnsignedInt(),
		Duration:      r.UnsignedInt(),
		RoundDuration: r.UnsignedInt(),
		StartingLives: r.UnsignedInt(),
		ScoringTypeID: r.UnsignedInt(),
		ScoreToWin:    r.UnsignedInt(),
		GameSpeed:     r.UnsignedInt(),
		DamageRatio:   r.UnsignedInt(),
		LevelSetID:    r.UnsignedInt(),
		Field38:       r.UnsignedInt(),
		Field3C:       r.UnsignedInt(),
		Field40:       r.UnsignedInt(),
		Field44:       r.UnsignedInt(),
		Variation:     r.UnsignedInt(),
	}
}

// HandicapSettings matches HandicapSettings_obj::ReadHandicapSettingsFromPacket.
type HandicapSettings struct {
	Enabled     bool
	StockOffset uint16
	DamageDealt uint32
	DamageTaken uint32
}

// WriteTo writes HandicapSettings to w.
func (h HandicapSettings) WriteTo(w *Writer) {
	w.Bool(h.Enabled)
	if !h.Enabled {
		return
	}
	w.UnsignedShort(h.StockOffset)
	w.UnsignedInt(h.DamageDealt)
	w.UnsignedInt(h.DamageTaken)
}

// ReadHandicapSettings reads HandicapSettings from r.
func ReadHandicapSettings(r *Reader) HandicapSettings {
	if !r.Bool() {
		return HandicapSettings{}
	}
	return HandicapSettings{
		Enabled:     true,
		StockOffset: r.UnsignedShort(),
		DamageDealt: r.UnsignedInt(),
		DamageTaken: r.UnsignedInt(),
	}
}
