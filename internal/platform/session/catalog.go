package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"sync"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

var (
	ErrNotFound          = errors.New("resource not found")
	ErrCorpusUnavailable = errors.New("corpus unavailable")
	ErrQuota             = errors.New("workspace quota")
	ErrBusy              = errors.New("workspace creation busy")
	ErrReconcile         = errors.New("workspace reconciliation required")
)

var resourceID = regexp.MustCompile(`^[scr]_[A-Za-z0-9_-]{8,64}$`)

func ValidSessionID(id string) bool { return resourceID.MatchString(id) && id[0] == 's' }
func ValidRunID(id string) bool     { return resourceID.MatchString(id) && id[0] == 'r' }

type Corpus struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// Administrator-only configuration: these fields NEVER enter public DTOs.
	Directory string           `json:"directory"`
	SHA256    string           `json:"sha256"`
	Readers   []auth.Principal `json:"readers"`
}

type PublicCorpus struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Catalog pins each ID to a version AND an administrator-published content hash.
// Grant updates may revoke access, but never change content under an existing ID.
type Catalog struct {
	mu         sync.RWMutex
	entries    map[string]Corpus
	generation string // immutable signing scope; excludes mutable reader grants
}

func NewCatalog(corpora []Corpus) (*Catalog, error) {
	if len(corpora) > 100 {
		return nil, errors.New("catalog capacity exceeded")
	}
	c := &Catalog{entries: make(map[string]Corpus)}
	for _, item := range corpora {
		if !resourceID.MatchString(item.ID) || item.ID[0] != 'c' || item.Name == "" || len([]rune(item.Name)) > 200 || item.Version == "" || len([]rune(item.Version)) > 128 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(item.SHA256) || item.Directory == "." || !filepath.IsLocal(item.Directory) {
			return nil, errors.New("invalid corpus configuration")
		}
		if _, found := c.entries[item.ID]; found {
			return nil, errors.New("duplicate corpus ID")
		}
		for _, p := range item.Readers {
			if !p.Valid() {
				return nil, errors.New("invalid corpus grant")
			}
		}
		item.Readers = append([]auth.Principal(nil), item.Readers...)
		c.entries[item.ID] = item
	}
	// An edited registry after restart must not splice newly configured IDs
	// into an old page. Only the signing context sees this digest, not users.
	ids := make([]string, 0, len(c.entries))
	for id := range c.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	h := sha256.New()
	for _, id := range ids {
		v := c.entries[id]
		// The version is a display string, not an ID: delimit it by byte length.
		io.WriteString(h, id+"\x00"+v.SHA256+"\x00"+strconv.Itoa(len(v.Version))+":"+v.Version)
	}
	c.generation = hex.EncodeToString(h.Sum(nil))
	return c, nil
}

func (c *Catalog) Generation() string { return c.generation }

func (c *Catalog) Authorized(p auth.Principal, id string) (Corpus, error) {
	if c == nil || !p.Valid() {
		return Corpus{}, ErrNotFound
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.authorized(p, id)
}

// authorized requires mu.RLock; each returned grant slice is detached.
func (c *Catalog) authorized(p auth.Principal, id string) (Corpus, error) {
	item, ok := c.entries[id]
	if ok {
		for _, reader := range item.Readers {
			if reader == p {
				item.Readers = append([]auth.Principal(nil), item.Readers...)
				return item, nil
			}
		}
	}
	return Corpus{}, ErrNotFound
}

// SetReaders is a trusted administrator operation, NEVER an HTTP/Agent field.
// Content identity cannot be changed; an empty list revokes all current grants.
func (c *Catalog) SetReaders(id string, readers []auth.Principal) error {
	if c == nil {
		return ErrNotFound
	}
	for _, p := range readers {
		if !p.Valid() {
			return ErrNotFound
		}
	}
	copy := append([]auth.Principal(nil), readers...)
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[id]
	if !ok {
		return ErrNotFound
	}
	item.Readers = copy
	c.entries[id] = item
	return nil
}

// GrantedSnapshot is internal query input: the content hash may constrain a
// database read but must never be returned in a public session or corpus DTO.
type GrantedSnapshot struct {
	PublicCorpus
	SHA256 string `json:"-"`
}

func (c *Catalog) GrantedSnapshots(p auth.Principal) []GrantedSnapshot {
	items := []GrantedSnapshot{}
	if c == nil || !p.Valid() {
		return items
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, item := range c.entries {
		if slices.Contains(item.Readers, p) {
			items = append(items, GrantedSnapshot{PublicCorpus{ID: item.ID, Name: item.Name, Version: item.Version}, item.SHA256})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items
}

func (c *Catalog) List(p auth.Principal) []PublicCorpus {
	grants := c.GrantedSnapshots(p)
	items := make([]PublicCorpus, len(grants))
	for i := range grants {
		items[i] = grants[i].PublicCorpus
	}
	return items
}
