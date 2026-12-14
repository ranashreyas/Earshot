package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sync"
)

// Secrets is a small encrypted key/value file for OAuth tokens
// (AES-256-GCM with SECRETS_KEY). Without a key it stores plaintext and warns.
type Secrets struct {
	path string
	aead cipher.AEAD
	mu   sync.Mutex
	m    map[string]json.RawMessage
}

func OpenSecrets(path, hexKey string) (*Secrets, error) {
	s := &Secrets{path: path, m: map[string]json.RawMessage{}}
	if hexKey != "" {
		key, err := hex.DecodeString(hexKey)
		if err != nil || len(key) != 32 {
			return nil, errors.New("SECRETS_KEY must be 64 hex characters")
		}
		block, _ := aes.NewCipher(key)
		s.aead, _ = cipher.NewGCM(block)
	} else {
		log.Printf("secrets: SECRETS_KEY not set, OAuth tokens will be stored unencrypted in %s", path)
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if s.aead != nil {
		ns := s.aead.NonceSize()
		if len(b) < ns {
			return nil, errors.New("secrets file corrupt")
		}
		if b, err = s.aead.Open(nil, b[:ns], b[ns:], nil); err != nil {
			return nil, errors.New("cannot decrypt secrets file (wrong SECRETS_KEY?)")
		}
	}
	return s, json.Unmarshal(b, &s.m)
}

func (s *Secrets) Get(k string, out any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[k]
	return ok && json.Unmarshal(v, out) == nil
}

func (s *Secrets) Set(k string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(v)
	s.m[k] = b
	data, _ := json.Marshal(s.m)
	if s.aead != nil {
		nonce := make([]byte, s.aead.NonceSize())
		rand.Read(nonce)
		data = s.aead.Seal(nonce, nonce, data, nil)
	}
	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		log.Printf("secrets: write: %v", err)
	}
}
