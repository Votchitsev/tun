package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

type tokenRecord struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Hash string `json:"hash"`
}

// Tokens stores access token hashes. A nonempty path persists changes atomically.
type Tokens struct {
	mu      sync.Mutex
	path    string
	records []tokenRecord
}

// NewMemoryTokens creates an in-memory token store for tests.
func NewMemoryTokens() *Tokens { return &Tokens{} }

// OpenTokens reads the persistent token store.
func OpenTokens(path string) (*Tokens, error) {
	t := &Tokens{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &t.records); err != nil {
		return nil, err
	}
	return t, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Create issues a token once and stores only its hash.
func (t *Tokens) Create(name string) (string, string, error) {
	if name == "" {
		return "", "", errors.New("name is required")
	}
	secret, err := randomHex(32)
	if err != nil {
		return "", "", err
	}
	id, err := randomHex(8)
	if err != nil {
		return "", "", err
	}
	h := sha256.Sum256([]byte(secret))
	t.mu.Lock()
	defer t.mu.Unlock()
	t.records = append(t.records, tokenRecord{ID: id, Name: name, Hash: hex.EncodeToString(h[:])})
	if err = t.save(); err != nil {
		t.records = t.records[:len(t.records)-1]
		return "", "", err
	}
	return secret, id, nil
}

// Revoke removes a token by identifier.
func (t *Tokens) Revoke(id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, r := range t.records {
		if r.ID == id {
			old := t.records
			t.records = append(append([]tokenRecord{}, old[:i]...), old[i+1:]...)
			if err := t.save(); err != nil {
				t.records = old
				return err
			}
			return nil
		}
	}
	return os.ErrNotExist
}

func (t *Tokens) find(secret string) string {
	h := sha256.Sum256([]byte(secret))
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.records {
		b, e := hex.DecodeString(r.Hash)
		if e == nil && subtle.ConstantTimeCompare(h[:], b) == 1 {
			return r.ID
		}
	}
	return ""
}

func (t *Tokens) save() error {
	if t.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(t.records)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(t.path), ".tokens-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), t.path)
}
