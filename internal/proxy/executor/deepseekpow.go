package executor

// DeepSeekHashV1 proof-of-work: SHA3-256 variant with round 0 skipped (23 rounds).
// Port of 9router open-sse/lib/deepseek-pow-hash.js. The state is kept as 50
// uint32 words, matching that implementation's Uint32Array view byte-for-byte,
// so absorbed bytes and emitted digests stay identical.

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const (
	dsBlockSize      = 136
	dsRounds         = 23
	dsMaxDifficulty  = 250000
	dsStateWords     = 50
	dsDigestBytesLen = 32
)

var (
	dsSHA3PI   [24]int
	dsSHA3ROTL [24]uint
	dsIotaH    [24]uint32
	dsIotaL    [24]uint32
)

func init() {
	// Round constants: LFSR generator ported from noble-hashes.
	r := uint64(1)
	x, y := 1, 0
	for round := 0; round < 24; round++ {
		nx := y
		ny := (2*x + 3*y) % 5
		x, y = nx, ny
		dsSHA3PI[round] = 2 * (5*y + x)
		dsSHA3ROTL[round] = uint(((round + 1) * (round + 2)) / 2 % 64)
		var t uint64
		for j := 0; j < 7; j++ {
			r = ((r << 1) ^ ((r >> 7) * 0x71)) % 256
			if r&2 != 0 {
				t ^= 1 << ((1 << uint(j)) - 1)
			}
		}
		dsIotaH[round] = uint32(t & 0xFFFFFFFF)
		dsIotaL[round] = uint32((t >> 32) & 0xFFFFFFFF)
	}
}

func dsRotlH(h, l uint32, s uint) uint32 {
	if s > 32 {
		return (l << (s - 32)) | (h >> (64 - s))
	}
	if s == 32 {
		return l
	}
	if s == 0 {
		return h
	}
	return (h << s) | (l >> (32 - s))
}

func dsRotlL(h, l uint32, s uint) uint32 {
	if s > 32 {
		return (h << (s - 32)) | (l >> (64 - s))
	}
	if s == 32 {
		return h
	}
	if s == 0 {
		return l
	}
	return (l << s) | (h >> (32 - s))
}

func dsKeccakP(s []uint32, rounds int) {
	var b [10]uint32
	for round := 24 - rounds; round < 24; round++ {
		for i := 0; i < 10; i++ {
			b[i] = s[i] ^ s[i+10] ^ s[i+20] ^ s[i+30] ^ s[i+40]
		}
		for i := 0; i < 10; i += 2 {
			idx1 := (i + 8) % 10
			idx0 := (i + 2) % 10
			b0 := b[idx0]
			b1 := b[idx0+1]
			th := dsRotlH(b0, b1, 1) ^ b[idx1]
			tl := dsRotlL(b0, b1, 1) ^ b[idx1+1]
			for j := 0; j < 50; j += 10 {
				s[i+j] ^= th
				s[i+j+1] ^= tl
			}
		}
		curH := s[2]
		curL := s[3]
		for t := 0; t < 24; t++ {
			shift := dsSHA3ROTL[t]
			th := dsRotlH(curH, curL, shift)
			tl := dsRotlL(curH, curL, shift)
			pi := dsSHA3PI[t]
			curH = s[pi]
			curL = s[pi+1]
			s[pi] = th
			s[pi+1] = tl
		}
		for j := 0; j < 50; j += 10 {
			b0 := s[j]
			b1 := s[j+1]
			b2 := s[j+2]
			b3 := s[j+3]
			s[j] ^= ^s[j+2] & s[j+4]
			s[j+1] ^= ^s[j+3] & s[j+5]
			s[j+2] ^= ^s[j+4] & s[j+6]
			s[j+3] ^= ^s[j+5] & s[j+7]
			s[j+4] ^= ^s[j+6] & s[j+8]
			s[j+5] ^= ^s[j+7] & s[j+9]
			s[j+6] ^= ^s[j+8] & b0
			s[j+7] ^= ^s[j+9] & b1
			s[j+8] ^= ^b0 & b2
			s[j+9] ^= ^b1 & b3
		}
		s[0] ^= dsIotaH[round]
		s[1] ^= dsIotaL[round]
	}
}

// dsXorByte XORs one byte into the little-endian byte view of the state,
// mirroring how the JS implementation writes into its Uint8Array.
func dsXorByte(state []uint32, pos int, v byte) {
	state[pos/4] ^= uint32(v) << (8 * uint(pos%4))
}

func dsStateByte(state []uint32, pos int) byte {
	return byte(state[pos/4] >> (8 * uint(pos%4)))
}

// dsAbsorbPrefix consumes prefix bytes and returns the tail position.
func dsAbsorbPrefix(state []uint32, prefix string) int {
	pos := 0
	for i := 0; i < len(prefix); i++ {
		dsXorByte(state, pos, prefix[i])
		pos++
		if pos == dsBlockSize {
			dsKeccakP(state, dsRounds)
			pos = 0
		}
	}
	return pos
}

// dsDigest returns the 32-byte DeepSeekHashV1 digest of prefix+nonce as hex.
func dsDigest(prefix, nonce string) []byte {
	var state [dsStateWords]uint32
	s := state[:]
	pos := dsAbsorbPrefix(s, prefix)
	for i := 0; i < len(nonce); i++ {
		dsXorByte(s, pos, nonce[i])
		pos++
		if pos == dsBlockSize {
			dsKeccakP(s, dsRounds)
			pos = 0
		}
	}
	dsXorByte(s, pos, 0x06)
	dsXorByte(s, dsBlockSize-1, 0x80)
	dsKeccakP(s, dsRounds)

	out := make([]byte, dsDigestBytesLen)
	for i := 0; i < dsDigestBytesLen; i++ {
		out[i] = dsStateByte(s, i)
	}
	return out
}

// dsSolvePow finds the nonce in [0, difficulty) whose digest equals challengeHex.
// The server picks a nonce below the difficulty bound and publishes its digest,
// so this is a bounded preimage search rather than an unbounded one.
func dsSolvePow(prefix, challengeHex string, difficulty int) (int, error) {
	if len(challengeHex) != 64 {
		return -1, fmt.Errorf("challenge must be a 64-char hash, got %d chars", len(challengeHex))
	}
	if difficulty < 1 || difficulty > dsMaxDifficulty {
		return -1, fmt.Errorf("difficulty must be 1-%d, got %d", dsMaxDifficulty, difficulty)
	}
	raw, err := hex.DecodeString(strings.ToLower(challengeHex))
	if err != nil {
		return -1, fmt.Errorf("challenge is not valid hex: %w", err)
	}

	var target [8]uint32
	for i := 0; i < 8; i++ {
		target[i] = uint32(raw[i*4]) | uint32(raw[i*4+1])<<8 |
			uint32(raw[i*4+2])<<16 | uint32(raw[i*4+3])<<24
	}

	var snap [dsStateWords]uint32
	scratch := snap[:]
	tailPos := dsAbsorbPrefix(scratch, prefix)

	for nonce := 0; nonce < difficulty; nonce++ {
		st := snap // value copy: fresh absorbed state per attempt
		pos := tailPos
		str := strconv.Itoa(nonce)
		for i := 0; i < len(str); i++ {
			dsXorByte(st[:], pos, str[i])
			pos++
			if pos == dsBlockSize {
				dsKeccakP(st[:], dsRounds)
				pos = 0
			}
		}
		dsXorByte(st[:], pos, 0x06)
		dsXorByte(st[:], dsBlockSize-1, 0x80)
		dsKeccakP(st[:], dsRounds)

		if st[0] == target[0] && st[1] == target[1] && st[2] == target[2] && st[3] == target[3] &&
			st[4] == target[4] && st[5] == target[5] && st[6] == target[6] && st[7] == target[7] {
			return nonce, nil
		}
	}
	return -1, nil
}
