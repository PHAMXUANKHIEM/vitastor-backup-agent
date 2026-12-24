package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

const (
	chunkSize      = 1 << 20
	flagZstd       = 1
	flagSealed     = 2
	nonceSize      = 12
	envelopeHeader = "VBDC\x01"
)

type chunkID [32]byte

func (id chunkID) String() string { return hex.EncodeToString(id[:]) }

// sealer turns plaintext chunks into the envelopes the console stores. It is safe for concurrent use.
type sealer struct {
	domain  string
	idKey   []byte
	aead    cipher.AEAD
	encoder *zstd.Encoder
}

func newSealer(domain, store string, master []byte, level int) (*sealer, error) {
	salt, err := hex.DecodeString(store)
	if err != nil || len(salt) != 32 || len(master) != 32 {
		return nil, fmt.Errorf("the console sent an invalid data key or store ID")
	}
	keys, err := hkdf.Key(sha256.New, master, salt, "vitastor-backup/chunks/"+domain, 64)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(keys[32:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	s := &sealer{domain: domain, idKey: keys[:32], aead: aead}
	if level > 0 {
		s.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
			zstd.WithSingleSegment(true), zstd.WithEncoderCRC(false), zstd.WithEncoderConcurrency(uploaders))
	}
	return s, err
}

func (s *sealer) identify(plain []byte) (id chunkID) {
	mac := hmac.New(sha256.New, s.idKey)
	mac.Write(plain)
	mac.Sum(id[:0])
	return id
}

func (s *sealer) seal(id chunkID, plain []byte) []byte {
	var nonce [nonceSize]byte
	rand.Read(nonce[:])
	return s.sealWith(nonce, id, plain)
}

func (s *sealer) sealWith(nonce [nonceSize]byte, id chunkID, plain []byte) []byte {
	flags, body := byte(flagSealed), plain
	if s.encoder != nil {
		if packed := s.encoder.EncodeAll(plain, nil); len(packed) < len(plain) {
			flags, body = flags|flagZstd, packed
		}
	}
	aad := append(append([]byte(envelopeHeader+s.domain), id[:]...), flags)
	out := make([]byte, 0, len(envelopeHeader)+1+nonceSize+len(body)+s.aead.Overhead())
	out = append(append(append(out, envelopeHeader...), flags), nonce[:]...)
	return s.aead.Seal(out, nonce[:], body, aad)
}
