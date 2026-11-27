package fake

import (
	"encoding/binary"
	"sync"
	"time"
)

const (
	tsPacketSize = 188
	tsSyncByte   = 0x47

	pidPAT   uint16 = 0x0000
	pidPMT   uint16 = 0x1000
	pidVideo uint16 = 0x0100

	defaultBitrateKbps = 3000
	pcrInterval        = 40 * time.Millisecond
	psiInterval        = 500 * time.Millisecond
)

// TS generates a deterministic MPEG-TS stream at a configured bitrate.
// It emits minimal PAT/PMT tables and a video PID carrying PCR timestamps
// in the adaptation field approximately every 40 ms of media time.
type TS struct {
	mu          sync.Mutex
	start       time.Duration // media time of the first packet
	bitrateBps  uint64
	targetTime  time.Duration
	pktsEmitted uint64
	lastPCR     time.Duration
	hasPCR      bool
	lastPSI     time.Duration
	hasPSI      bool

	ccPAT   uint8
	ccPMT   uint8
	ccVideo uint8
}

// NewTS creates a new MPEG-TS generator targeting bitrateKbps.
// Values <= 0 default to 3000 kbps.
func NewTS(bitrateKbps int) *TS {
	if bitrateKbps <= 0 {
		bitrateKbps = defaultBitrateKbps
	}
	return &TS{
		bitrateBps: uint64(bitrateKbps) * 1000,
	}
}

// NewTSAt is like NewTS but the first packet carries media time start: it models joining a live
// channel whose clock has been running for a while (the real provider keeps one clock per channel).
func NewTSAt(bitrateKbps int, start time.Duration) *TS {
	t := NewTS(bitrateKbps)
	t.start = start
	t.targetTime = start
	return t
}

// Next returns MPEG-TS packets covering the next duration d of media time.
// The returned byte slice length is always a multiple of 188 bytes.
func (t *TS) Next(d time.Duration) []byte {
	if d <= 0 {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.targetTime += d

	var out []byte
	for t.packetTime(t.pktsEmitted) < t.targetTime {
		now := t.packetTime(t.pktsEmitted)

		// Emit PAT and PMT initially and periodically so mid-stream joiners can demux.
		if !t.hasPSI || now-t.lastPSI >= psiInterval {
			out = append(out, t.makePAT()...)
			t.pktsEmitted++

			// Ensure room for PMT if still under target, or always emit PMT paired with PAT.
			out = append(out, t.makePMT()...)
			t.pktsEmitted++

			t.lastPSI = now
			t.hasPSI = true
			continue
		}

		needPCR := !t.hasPCR || now-t.lastPCR >= pcrInterval
		randomAccess := needPCR && (!t.hasPCR || now == t.lastPSI || now-t.lastPSI < 2*time.Millisecond)
		out = append(out, t.makeVideo(now, needPCR, randomAccess)...)
		if needPCR {
			t.lastPCR = quantizePCR(now)
			t.hasPCR = true
		}
		t.pktsEmitted++
	}

	return out
}

// MediaTime returns the current media time (the timestamp of the last emitted PCR).
func (t *TS) MediaTime() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastPCR
}

func (t *TS) packetTime(pktIdx uint64) time.Duration {
	// bits = pktIdx * 188 * 8 = pktIdx * 1504
	bits := pktIdx * tsPacketSize * 8
	secs := bits / t.bitrateBps
	rem := bits % t.bitrateBps
	ns := (rem * 1_000_000_000) / t.bitrateBps
	return t.start + time.Duration(secs)*time.Second + time.Duration(ns)
}

func (t *TS) makePAT() []byte {
	pkt := makeFillerPacket(pidPAT, true, 0x01, t.ccPAT)
	t.ccPAT = (t.ccPAT + 1) & 0x0F

	// Pointer field (0x00) + PAT section (16 bytes total including CRC32).
	sec := pkt[5 : 5+12]
	sec[0] = 0x00 // table_id: PAT
	sec[1] = 0xB0 // section_syntax_indicator=1, '0', reserved=11
	sec[2] = 0x0D // section_length = 13 (9 header/prog + 4 CRC)
	sec[3] = 0x00 // transport_stream_id MSB
	sec[4] = 0x01 // transport_stream_id LSB
	sec[5] = 0xC1 // reserved=11, version=0, current_next=1
	sec[6] = 0x00 // section_number
	sec[7] = 0x00 // last_section_number
	sec[8] = 0x00 // program_number MSB (1)
	sec[9] = 0x01 // program_number LSB
	sec[10] = 0xE0 | byte((pidPMT>>8)&0x1F)
	sec[11] = byte(pidPMT & 0xFF)

	crc := mpegCRC32(sec)
	binary.BigEndian.PutUint32(pkt[4:][1+len(sec):1+len(sec)+4], crc)
	pkt[4] = 0x00 // pointer_field
	return pkt
}

func (t *TS) makePMT() []byte {
	pkt := makeFillerPacket(pidPMT, true, 0x01, t.ccPMT)
	t.ccPMT = (t.ccPMT + 1) & 0x0F

	pkt[4] = 0x00 // pointer_field
	sec := pkt[5 : 5+17]
	sec[0] = 0x02 // table_id: PMT
	sec[1] = 0xB0
	sec[2] = 0x12 // section_length = 18 (14 bytes + 4 CRC)
	sec[3] = 0x00 // program_number MSB (1)
	sec[4] = 0x01 // program_number LSB
	sec[5] = 0xC1 // reserved=11, version=0, current_next=1
	sec[6] = 0x00 // section_number
	sec[7] = 0x00 // last_section_number
	sec[8] = 0xE0 | byte((pidVideo>>8)&0x1F)
	sec[9] = byte(pidVideo & 0xFF)
	sec[10] = 0xF0 // reserved=1111, program_info_length=0
	sec[11] = 0x00
	sec[12] = 0x1B // stream_type: H.264 / AVC
	sec[13] = 0xE0 | byte((pidVideo>>8)&0x1F)
	sec[14] = byte(pidVideo & 0xFF)
	sec[15] = 0xF0 // reserved=1111, ES_info_length=0
	sec[16] = 0x00

	crc := mpegCRC32(sec)
	binary.BigEndian.PutUint32(pkt[5+len(sec):5+len(sec)+4], crc)
	return pkt
}

func (t *TS) makeVideo(mediaTime time.Duration, withPCR, randomAccess bool) []byte {
	afc := uint8(0x01) // payload only
	if withPCR || randomAccess {
		afc = 0x03 // adaptation field + payload
	}

	pkt := makeFillerPacket(pidVideo, randomAccess, afc, t.ccVideo)
	t.ccVideo = (t.ccVideo + 1) & 0x0F

	payloadStart := 4
	if afc == 0x03 {
		if withPCR {
			pkt[4] = 7 // adaptation_field_length: 1 flag byte + 6 PCR bytes
			var flags byte = 0x10
			if randomAccess {
				flags |= 0x40 // random_access_indicator
			}
			pkt[5] = flags
			encodePCR(pkt[6:12], mediaTime)
			payloadStart = 12
		} else {
			pkt[4] = 1 // adaptation_field_length: 1 flag byte
			pkt[5] = 0x40
			payloadStart = 6
		}
	}

	if randomAccess && payloadStart+9 <= tsPacketSize {
		// Minimal PES video packet header so demuxers recognize an access unit.
		copy(pkt[payloadStart:], []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x00, 0x00})
	}
	return pkt
}

func makeFillerPacket(pid uint16, pusi bool, afc, cc uint8) []byte {
	pkt := make([]byte, tsPacketSize)
	for i := range pkt {
		pkt[i] = 0xFF
	}
	pkt[0] = tsSyncByte
	b1 := byte((pid >> 8) & 0x1F)
	if pusi {
		b1 |= 0x40
	}
	pkt[1] = b1
	pkt[2] = byte(pid & 0xFF)
	pkt[3] = ((afc & 0x03) << 4) | (cc & 0x0F)
	return pkt
}

func quantizePCR(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	secs := uint64(d / time.Second)
	remNs := uint64(d % time.Second)
	base := secs*90000 + (remNs*90000)/1_000_000_000
	s := base / 90000
	r := base % 90000
	return time.Duration(s)*time.Second + time.Duration((r*1_000_000_000)/90000)
}

func encodePCR(dst []byte, d time.Duration) {
	if d < 0 {
		d = 0
	}
	secs := uint64(d / time.Second)
	remNs := uint64(d % time.Second)
	base := secs*90000 + (remNs*90000)/1_000_000_000

	dst[0] = byte(base >> 25)
	dst[1] = byte(base >> 17)
	dst[2] = byte(base >> 9)
	dst[3] = byte(base >> 1)
	dst[4] = byte((base&0x01)<<7) | 0x7E // 6 reserved bits set to 1, ext bit 8 = 0
	dst[5] = 0x00
}

// PacketPCR extracts the PCR from a 188-byte MPEG-TS packet, converting its
// 90 kHz base clock into a time.Duration. Returns (0, false) if pkt is too
// short, lacks a sync byte, or does not contain a PCR in its adaptation field.
func PacketPCR(pkt []byte) (time.Duration, bool) {
	if len(pkt) < tsPacketSize || pkt[0] != tsSyncByte {
		return 0, false
	}
	afc := (pkt[3] >> 4) & 0x03
	if afc != 2 && afc != 3 {
		return 0, false
	}
	afLen := int(pkt[4])
	if afLen < 7 || 5+afLen > tsPacketSize {
		return 0, false
	}
	if pkt[5]&0x10 == 0 {
		return 0, false
	}

	base := (uint64(pkt[6]) << 25) |
		(uint64(pkt[7]) << 17) |
		(uint64(pkt[8]) << 9) |
		(uint64(pkt[9]) << 1) |
		(uint64(pkt[10]) >> 7)

	secs := base / 90000
	rem := base % 90000
	return time.Duration(secs)*time.Second + time.Duration((rem*1_000_000_000)/90000), true
}

func mpegCRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
