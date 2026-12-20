package muselink

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

const (
	noiseProtocolName = "Noise_XX_25519_AESGCM_SHA256"
	noiseKeySize      = 32
	noiseTagSize      = 16
	noiseMinMsg2Len   = noiseKeySize + (noiseKeySize + noiseTagSize) + noiseTagSize
	noiseMaxMsgLen    = 65535
	noiseMaxNonce     = (uint64(1) << 53) - 1
)

// CipherStream encrypts or decrypts sequential transport messages using
// AES-256-GCM with the Noise nonce layout (4 zero bytes + 8-byte big-endian counter).
type CipherStream struct {
	mu     sync.Mutex
	aead   cipher.AEAD
	nonce  uint64
	closed bool
}

func newCipherStream(key []byte) (*CipherStream, error) {
	aead, err := newAESGCM(key)
	if err != nil {
		return nil, err
	}
	return &CipherStream{aead: aead}, nil
}

func (c *CipherStream) Encrypt(plaintext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.nonce >= noiseMaxNonce {
		c.closed = true
		return nil, errors.New("muselink: noise cipher closed")
	}
	var iv [12]byte
	binary.BigEndian.PutUint64(iv[4:], c.nonce)
	c.nonce++
	return c.aead.Seal(nil, iv[:], plaintext, nil), nil
}

func (c *CipherStream) Decrypt(ciphertext []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.nonce >= noiseMaxNonce {
		c.closed = true
		return nil, errors.New("muselink: noise cipher closed")
	}
	var iv [12]byte
	binary.BigEndian.PutUint64(iv[4:], c.nonce)
	out, err := c.aead.Open(nil, iv[:], ciphertext, nil)
	if err != nil {
		c.closed = true
		return nil, fmt.Errorf("muselink: noise decrypt: %w", err)
	}
	c.nonce++
	return out, nil
}

// Handshake holds the initiator state for Noise_XX_25519_AESGCM_SHA256.
type Handshake struct {
	ephemeral *ecdh.PrivateKey
	msg1      []byte
	consumed  bool
}

// StartHandshake generates an ephemeral X25519 key pair for Noise_XX message 1.
func StartHandshake() (*Handshake, error) {
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("muselink: generate ephemeral key: %w", err)
	}
	pub := eph.PublicKey().Bytes()
	msg1 := make([]byte, len(pub))
	copy(msg1, pub)
	return &Handshake{ephemeral: eph, msg1: msg1}, nil
}

// Message1 returns the 32-byte initiator handshake message 1.
func (h *Handshake) Message1() []byte {
	out := make([]byte, len(h.msg1))
	copy(out, h.msg1)
	return out
}

// HandshakeResult contains message 3 and the split transport cipher streams.
type HandshakeResult struct {
	Message3 []byte
	Outbound *CipherStream
	Inbound  *CipherStream
}

// Finish processes the responder's message 2 and returns message 3 plus
// the transport encrypt/decrypt streams.
func (h *Handshake) Finish(msg2 []byte) (*HandshakeResult, error) {
	if h.consumed {
		return nil, errors.New("muselink: handshake already consumed")
	}
	h.consumed = true
	if len(msg2) < noiseMinMsg2Len || len(msg2) > noiseMaxMsgLen {
		return nil, fmt.Errorf("muselink: invalid noise message 2 length %d", len(msg2))
	}

	var protocol [32]byte
	copy(protocol[:], noiseProtocolName)
	ck := protocol[:]

	// Empty prologue and message 1's empty payload both enter the transcript.
	transcript := sha256Concat(protocol[:])
	transcript = sha256Concat(transcript, h.msg1)
	transcript = sha256Concat(transcript)

	remoteEphBytes := msg2[:32]
	remoteEph, err := ecdh.X25519().NewPublicKey(remoteEphBytes)
	if err != nil {
		return nil, fmt.Errorf("muselink: invalid remote ephemeral key: %w", err)
	}
	transcript = sha256Concat(transcript, remoteEphBytes)

	eeShared, err := h.ephemeral.ECDH(remoteEph)
	if err != nil {
		return nil, fmt.Errorf("muselink: ee dh: %w", err)
	}
	ck, eeKey := noiseHKDF2(ck, eeShared)

	encryptedStatic := msg2[32:80]
	remoteStaticBytes, err := noiseDecrypt(eeKey, 0, encryptedStatic, transcript)
	if err != nil {
		return nil, fmt.Errorf("muselink: decrypt remote static: %w", err)
	}
	remoteStatic, err := ecdh.X25519().NewPublicKey(remoteStaticBytes)
	if err != nil {
		return nil, fmt.Errorf("muselink: invalid remote static key: %w", err)
	}
	transcript = sha256Concat(transcript, encryptedStatic)

	esShared, err := h.ephemeral.ECDH(remoteStatic)
	if err != nil {
		return nil, fmt.Errorf("muselink: es dh: %w", err)
	}
	ck, esKey := noiseHKDF2(ck, esShared)

	encryptedPayload := msg2[80:]
	if _, err := noiseDecrypt(esKey, 0, encryptedPayload, transcript); err != nil {
		return nil, fmt.Errorf("muselink: decrypt msg2 payload: %w", err)
	}
	transcript = sha256Concat(transcript, encryptedPayload)

	localStatic, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("muselink: generate static key: %w", err)
	}
	encryptedLocal, err := noiseEncrypt(esKey, 1, localStatic.PublicKey().Bytes(), transcript)
	if err != nil {
		return nil, fmt.Errorf("muselink: encrypt local static: %w", err)
	}
	transcript = sha256Concat(transcript, encryptedLocal)

	seShared, err := localStatic.ECDH(remoteEph)
	if err != nil {
		return nil, fmt.Errorf("muselink: se dh: %w", err)
	}
	ck, seKey := noiseHKDF2(ck, seShared)

	tag, err := noiseEncrypt(seKey, 0, nil, transcript)
	if err != nil {
		return nil, fmt.Errorf("muselink: encrypt msg3 payload: %w", err)
	}

	outKey, inKey := noiseHKDF2(ck, nil)
	outbound, err := newCipherStream(outKey)
	if err != nil {
		return nil, err
	}
	inbound, err := newCipherStream(inKey)
	if err != nil {
		return nil, err
	}

	msg3 := make([]byte, 0, len(encryptedLocal)+len(tag))
	msg3 = append(msg3, encryptedLocal...)
	msg3 = append(msg3, tag...)
	return &HandshakeResult{
		Message3: msg3,
		Outbound: outbound,
		Inbound:  inbound,
	}, nil
}

func newAESGCM(key []byte) (cipher.AEAD, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(blk)
}

func noiseEncrypt(key []byte, counter uint64, plaintext, ad []byte) ([]byte, error) {
	aead, err := newAESGCM(key)
	if err != nil {
		return nil, err
	}
	var iv [12]byte
	binary.BigEndian.PutUint64(iv[4:], counter)
	return aead.Seal(nil, iv[:], plaintext, ad), nil
}

func noiseDecrypt(key []byte, counter uint64, ciphertext, ad []byte) ([]byte, error) {
	aead, err := newAESGCM(key)
	if err != nil {
		return nil, err
	}
	var iv [12]byte
	binary.BigEndian.PutUint64(iv[4:], counter)
	return aead.Open(nil, iv[:], ciphertext, ad)
}

func sha256Concat(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// noiseHKDF2 implements Noise's HKDF(chaining_key, input_key_material, 2) with SHA-256.
func noiseHKDF2(ck, ikm []byte) (out1, out2 []byte) {
	temp := hmacSHA256(ck, ikm)
	out1 = hmacSHA256(temp, []byte{0x01})
	buf := make([]byte, len(out1)+1)
	copy(buf, out1)
	buf[len(out1)] = 0x02
	out2 = hmacSHA256(temp, buf)
	return out1, out2
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}
