package vod

const (
	chunkSize       int64 = 4 << 20   // 4 MiB per bitmap chunk
	seekThreshold   int64 = 64 << 20  // 64 MiB: seek priority threshold
	aheadThreshold  int64 = 256 << 20 // 256 MiB: interactive -> background demotion threshold
	readBufferSize  int   = 128 << 10 // 128 KiB per disk/network read
	writeBufferSize int   = 128 << 10 // 128 KiB per upstream read
)

// chunkBitmap tracks which 4 MiB chunks of a file have been completely written to disk.
type chunkBitmap struct {
	numChunks int
	bits      []byte
}

func newChunkBitmap(fileSize int64, raw []byte) chunkBitmap {
	n := chunksForSize(fileSize)
	need := (n + 7) / 8
	bits := make([]byte, need)
	if len(raw) > 0 {
		copy(bits, raw)
		// Clear any trailing bits beyond numChunks.
		if rem := n % 8; rem != 0 && need > 0 {
			bits[need-1] &= (1 << uint(rem)) - 1
		}
	}
	return chunkBitmap{numChunks: n, bits: bits}
}

func chunksForSize(fileSize int64) int {
	if fileSize <= 0 {
		return 0
	}
	return int((fileSize + chunkSize - 1) / chunkSize)
}

func (b *chunkBitmap) has(idx int) bool {
	if idx < 0 || idx >= b.numChunks {
		return false
	}
	return b.bits[idx/8]&(1<<uint(idx%8)) != 0
}

func (b *chunkBitmap) set(idx int) bool {
	if idx < 0 || idx >= b.numChunks {
		return false
	}
	mask := byte(1 << uint(idx%8))
	if b.bits[idx/8]&mask != 0 {
		return false
	}
	b.bits[idx/8] |= mask
	return true
}

func (b *chunkBitmap) setAll() {
	for i := range b.bits {
		b.bits[i] = 0xFF
	}
	if rem := b.numChunks % 8; rem != 0 && len(b.bits) > 0 {
		b.bits[len(b.bits)-1] = (1 << uint(rem)) - 1
	}
}

// firstMissing returns the lowest missing chunk index >= from, or -1 if none.
func (b *chunkBitmap) firstMissing(from int) int {
	if from < 0 {
		from = 0
	}
	for i := from; i < b.numChunks; i++ {
		if !b.has(i) {
			return i
		}
	}
	return -1
}

func (b *chunkBitmap) allComplete() bool {
	return b.firstMissing(0) == -1
}

func (b *chunkBitmap) downloadedBytes(fileSize int64) int64 {
	if fileSize <= 0 || b.numChunks == 0 {
		return 0
	}
	var total int64
	for i := 0; i < b.numChunks; i++ {
		if !b.has(i) {
			continue
		}
		start := int64(i) * chunkSize
		end := start + chunkSize
		if end > fileSize {
			end = fileSize
		}
		total += end - start
	}
	return total
}

func (b *chunkBitmap) cloneBytes() []byte {
	if len(b.bits) == 0 {
		return nil
	}
	out := make([]byte, len(b.bits))
	copy(out, b.bits)
	return out
}
