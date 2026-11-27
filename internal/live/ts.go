package live

import "time"

// MPEG-TS helpers. Only what the engine needs: sync, PID, PCR, random access, PAT parsing.

const (
	pktSize  = 188
	syncByte = 0x47
	pidPAT   = 0x0000
	// pcrWrap is the period of the 33-bit, 90 kHz PCR base.
	pcrWrap = time.Duration(1<<33) * time.Second / 90000
)

func pktPID(p []byte) uint16 { return uint16(p[1]&0x1f)<<8 | uint16(p[2]) }

func pktPUSI(p []byte) bool { return p[1]&0x40 != 0 }

func hasAdaptation(p []byte) bool {
	afc := (p[3] >> 4) & 0x03
	return (afc == 2 || afc == 3) && p[4] > 0
}

// pktPCR returns the PCR of a packet, if it carries one.
func pktPCR(p []byte) (time.Duration, bool) {
	if !hasAdaptation(p) || p[4] < 7 || p[5]&0x10 == 0 {
		return 0, false
	}
	base := uint64(p[6])<<25 | uint64(p[7])<<17 | uint64(p[8])<<9 | uint64(p[9])<<1 | uint64(p[10])>>7
	return time.Duration(base/90000)*time.Second + time.Duration(base%90000*1_000_000_000/90000), true
}

// pktRandomAccess reports the random_access_indicator (a point where decoding can start).
func pktRandomAccess(p []byte) bool { return hasAdaptation(p) && p[5]&0x40 != 0 }

// payload returns the packet payload, or nil.
func payload(p []byte) []byte {
	afc := (p[3] >> 4) & 0x03
	switch afc {
	case 1:
		return p[4:]
	case 3:
		off := 5 + int(p[4])
		if off >= pktSize {
			return nil
		}
		return p[off:]
	default:
		return nil
	}
}

// patPMTPIDs returns the PMT PIDs listed in a PAT packet that starts a section.
func patPMTPIDs(p []byte) []uint16 {
	if !pktPUSI(p) {
		return nil
	}
	pl := payload(p)
	if len(pl) < 1 {
		return nil
	}
	sec := pl[1+int(pl[0]):]
	if len(sec) < 8 || sec[0] != 0x00 {
		return nil
	}
	secLen := int(sec[1]&0x0f)<<8 | int(sec[2])
	end := 3 + secLen - 4 // drop CRC
	if end > len(sec) {
		end = len(sec)
	}
	var pids []uint16
	for i := 8; i+4 <= end; i += 4 {
		prog := uint16(sec[i])<<8 | uint16(sec[i+1])
		pid := uint16(sec[i+2]&0x1f)<<8 | uint16(sec[i+3])
		if prog != 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// pcrDelta returns b-a on the PCR circle, in (-pcrWrap/2, pcrWrap/2].
func pcrDelta(a, b time.Duration) time.Duration {
	d := (b - a) % pcrWrap
	if d > pcrWrap/2 {
		d -= pcrWrap
	} else if d <= -pcrWrap/2 {
		d += pcrWrap
	}
	return d
}

// aligner turns an arbitrary byte stream into whole 188-byte packets, resyncing on 0x47.
type aligner struct{ carry []byte }

func (a *aligner) feed(b []byte) []byte {
	buf := append(a.carry, b...)
	start := 0
	// Resync: find a sync byte confirmed by the next one (when available).
	for start < len(buf) {
		if buf[start] == syncByte && (start+pktSize >= len(buf) || buf[start+pktSize] == syncByte) {
			break
		}
		start++
	}
	buf = buf[start:]
	n := len(buf) - len(buf)%pktSize
	out := make([]byte, n)
	copy(out, buf[:n])
	a.carry = append(a.carry[:0], buf[n:]...)
	// Drop packets that lost sync in the middle.
	w := 0
	for i := 0; i < len(out); i += pktSize {
		if out[i] == syncByte {
			if w != i {
				copy(out[w:w+pktSize], out[i:i+pktSize])
			}
			w += pktSize
		}
	}
	return out[:w]
}

func (a *aligner) reset() { a.carry = a.carry[:0] }
