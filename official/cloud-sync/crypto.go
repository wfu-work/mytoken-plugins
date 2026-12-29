package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	envelopeVersion  = 1
	envelopeKDFName  = "pbkdf2-sha256"
	pbkdf2Iterations = 100000
	minPBKDF2Iter    = 10000
	maxPBKDF2Iter    = 2000000
	saltSizeBytes    = 16
	aes256KeyBytes   = 32
)

var (
	ErrEmptyPassphrase = errors.New("cloud-sync: encryption passphrase is required")
	ErrInvalidEnvelope = errors.New("cloud-sync: invalid encrypted envelope")
	ErrDecryptFailed   = errors.New("cloud-sync: decryption failed (wrong passphrase or corrupted payload)")
)

// EncryptedEnvelope is the portable JSON wire format uploaded to WebDAV or S3.
type EncryptedEnvelope struct {
	Version       int    `json:"v"`
	KDF           string `json:"kdf"`
	Iterations    int    `json:"iter"`
	SaltB64       string `json:"salt_b64"`
	NonceB64      string `json:"nonce_b64"`
	CiphertextB64 string `json:"ciphertext_b64"`
}

// pbkdf2HMACSHA256 implements RFC 8018 PBKDF2-HMAC-SHA256 using only Go stdlib.
func pbkdf2HMACSHA256(password, salt []byte, iter, keyLen int) []byte {
	const hashLen = sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockBuf [4]byte

	for block := 1; block <= numBlocks; block++ {
		prf := hmac.New(sha256.New, password)
		prf.Write(salt)
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))
		prf.Write(blockBuf[:])
		u := prf.Sum(nil)
		t := make([]byte, hashLen)
		copy(t, u)

		for i := 2; i <= iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func envelopeAAD(version int, kdf string, iter int) []byte {
	return []byte(fmt.Sprintf("mytoken-cloud-sync:v=%d;kdf=%s;iter=%d", version, kdf, iter))
}

// EncryptEnvelope encrypts plaintext into a versioned PBKDF2-HMAC-SHA256 + AES-256-GCM JSON envelope.
func EncryptEnvelope(plaintext []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, ErrEmptyPassphrase
	}
	salt := make([]byte, saltSizeBytes)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("cloud-sync: generate salt: %w", err)
	}

	key := pbkdf2HMACSHA256([]byte(passphrase), salt, pbkdf2Iterations, aes256KeyBytes)
	defer clear(key)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("cloud-sync: init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("cloud-sync: init aes-gcm: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("cloud-sync: generate nonce: %w", err)
	}

	aad := envelopeAAD(envelopeVersion, envelopeKDFName, pbkdf2Iterations)
	ciphertext := gcm.Seal(nil, nonce, plaintext, aad)

	env := EncryptedEnvelope{
		Version:       envelopeVersion,
		KDF:           envelopeKDFName,
		Iterations:    pbkdf2Iterations,
		SaltB64:       base64.StdEncoding.EncodeToString(salt),
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		CiphertextB64: base64.StdEncoding.EncodeToString(ciphertext),
	}
	return json.Marshal(env)
}

// DecryptEnvelope authenticates and decrypts a JSON envelope produced by EncryptEnvelope.
func DecryptEnvelope(raw []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, ErrEmptyPassphrase
	}
	var env EncryptedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidEnvelope, err)
	}
	if env.Version != envelopeVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidEnvelope, env.Version)
	}
	if env.KDF != envelopeKDFName {
		return nil, fmt.Errorf("%w: unsupported kdf %q", ErrInvalidEnvelope, env.KDF)
	}
	if env.Iterations < minPBKDF2Iter || env.Iterations > maxPBKDF2Iter {
		return nil, fmt.Errorf("%w: invalid iteration count %d", ErrInvalidEnvelope, env.Iterations)
	}

	salt, err := base64.StdEncoding.DecodeString(env.SaltB64)
	if err != nil || len(salt) < 8 {
		return nil, fmt.Errorf("%w: invalid salt", ErrInvalidEnvelope)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.NonceB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid nonce", ErrInvalidEnvelope)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.CiphertextB64)
	if err != nil || len(ciphertext) == 0 {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrInvalidEnvelope)
	}

	key := pbkdf2HMACSHA256([]byte(passphrase), salt, env.Iterations, aes256KeyBytes)
	defer clear(key)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("cloud-sync: init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("cloud-sync: init aes-gcm: %w", err)
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("%w: invalid nonce length %d", ErrInvalidEnvelope, len(nonce))
	}

	aad := envelopeAAD(env.Version, env.KDF, env.Iterations)
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	return plaintext, nil
}
