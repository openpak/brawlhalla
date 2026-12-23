package netlib

import (
	"bytes"
	"testing"
)

func TestUDPClientDatagramRoundTrip(t *testing.T) {
	in1 := New(PlayerInput)
	in1.W.WriteBits(4, 1)
	in1.W.UnsignedInt(1200)
	in1.W.WriteBits(14, 0x0155)

	in2 := New(PlayerInput)
	in2.W.WriteBits(4, 1)
	in2.W.UnsignedInt(1216)
	in2.W.WriteBits(14, 0x02aa)

	orig := &UDPClientDatagram{
		UserID:     42,
		SecretKey:  0x1337,
		IsIndexed:  true,
		FirstIndex: 5,
		Packets:    []*Packet{in1.Finish(), in2.Finish()},
	}
	raw, err := orig.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeUDPClientDatagram(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.UserID != 42 || got.SecretKey != 0x1337 || !got.IsIndexed || got.FirstIndex != 5 || len(got.Packets) != 2 {
		t.Fatalf("unexpected decoded datagram: %+v", got)
	}
	for i, pk := range got.Packets {
		if pk.Type != orig.Packets[i].Type || !bytes.Equal(pk.Payload, orig.Packets[i].Payload) {
			t.Fatalf("packet %d mismatch", i)
		}
	}

	// Unindexed ACK datagram
	ack := New(LastUdpIndexRecv)
	ack.W.UnsignedShort(6)
	unidx := &UDPClientDatagram{
		UserID:    42,
		SecretKey: 0x1337,
		IsIndexed: false,
		Packets:   []*Packet{ack.Finish()},
	}
	rawAck, err := unidx.Encode()
	if err != nil {
		t.Fatal(err)
	}
	gotAck, err := DecodeUDPClientDatagram(rawAck)
	if err != nil {
		t.Fatal(err)
	}
	if gotAck.IsIndexed || len(gotAck.Packets) != 1 || gotAck.Packets[0].Type != LastUdpIndexRecv {
		t.Fatalf("unexpected unindexed ack: %+v", gotAck)
	}
	if v := NewReader(gotAck.Packets[0].Payload).UnsignedShort(); v != 6 {
		t.Fatalf("ack index = %d, want 6", v)
	}
}

func TestUDPServerDatagramRoundTrip(t *testing.T) {
	b := New(PlayerInputBundle)
	b.W.UnsignedInt(500)
	b.W.UnsignedInt(1)
	b.W.WriteBits(4, 2)
	b.W.UnsignedInt(484)
	b.W.WriteBits(14, 0x001f)
	pkt := b.Finish()

	srv := &UDPServerDatagram{
		IsIndexed:  true,
		FirstIndex: 11,
		Packets:    []*Packet{pkt},
	}
	raw, err := srv.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeUDPServerDatagram(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsIndexed || got.FirstIndex != 11 || len(got.Packets) != 1 || !bytes.Equal(got.Packets[0].Payload, pkt.Payload) {
		t.Fatalf("server datagram mismatch: %+v", got)
	}

	// Unindexed server datagram
	unidx := &UDPServerDatagram{IsIndexed: false, Packets: []*Packet{pkt}}
	raw2, err := unidx.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got2, err := DecodeUDPServerDatagram(raw2)
	if err != nil {
		t.Fatal(err)
	}
	if got2.IsIndexed || len(got2.Packets) != 1 || got2.Packets[0].Type != PlayerInputBundle {
		t.Fatalf("unindexed server datagram mismatch: %+v", got2)
	}
}

func TestTCPIndexedPayloadRoundTrip(t *testing.T) {
	inner := New(PlayerInput)
	inner.W.WriteBits(4, 3)
	inner.W.UnsignedInt(999)
	inner.W.WriteBits(14, 0x3fff)

	orig := &TCPIndexedPayload{
		LastAckIndex: 7,
		FirstIndex:   12,
		Packets:      []*Packet{inner.Finish()},
	}
	raw, err := orig.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeTCPIndexedPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastAckIndex != 7 || got.FirstIndex != 12 || len(got.Packets) != 1 {
		t.Fatalf("unexpected TCP indexed payload: %+v", got)
	}
	r := NewReader(got.Packets[0].Payload)
	if r.ReadBits(4) != 3 || r.UnsignedInt() != 999 || r.ReadBits(14) != 0x3fff || r.Err() != nil {
		t.Fatal("inner input payload mismatch")
	}

	// ACK-only payload (no inner packets)
	ackOnly := &TCPIndexedPayload{LastAckIndex: 15}
	rawAck, err := ackOnly.Encode()
	if err != nil {
		t.Fatal(err)
	}
	gotAck, err := DecodeTCPIndexedPayload(rawAck)
	if err != nil {
		t.Fatal(err)
	}
	if gotAck.LastAckIndex != 15 || len(gotAck.Packets) != 0 {
		t.Fatalf("ack-only mismatch: %+v", gotAck)
	}
}

func TestGameSettingsAndHandicapRoundTrip(t *testing.T) {
	gs := DefaultGameSettings()
	gs.Flags = 1
	gs.MaxPlayers = 8
	gs.Variation = 3
	h := HandicapSettings{Enabled: true, StockOffset: 2, DamageDealt: 120, DamageTaken: 80}
	hOff := HandicapSettings{}

	var w Writer
	gs.WriteTo(&w)
	h.WriteTo(&w)
	hOff.WriteTo(&w)

	r := NewReader(w.Bytes())
	gotGS := ReadGameSettings(r)
	gotH := ReadHandicapSettings(r)
	gotHOff := ReadHandicapSettings(r)
	if r.Err() != nil || r.Remaining() >= 8 {
		t.Fatalf("err=%v remaining=%d", r.Err(), r.Remaining())
	}
	if gotGS != gs {
		t.Fatalf("GameSettings mismatch: got %+v want %+v", gotGS, gs)
	}
	if gotH != h {
		t.Fatalf("HandicapSettings mismatch: got %+v want %+v", gotH, h)
	}
	if gotHOff != hOff {
		t.Fatalf("disabled HandicapSettings mismatch: got %+v", gotHOff)
	}
}
