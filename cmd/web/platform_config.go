package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

type platformConfig struct {
	Roots           workspace.Roots    `json:"roots"`
	Corpora         []workspace.Corpus `json:"corpora"`
	LocalPrincipals []auth.Principal   `json:"local_principals"`
	Runtime         *webRuntimeConfig  `json:"runtime,omitempty"`
}

func loadPlatformConfig(name string) (cfg platformConfig, resultErr error) {
	if name == "" {
		return cfg, errors.New("missing platform configuration")
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return cfg, errors.New("configuration must be a private regular file")
	}
	f, err := os.Open(name)
	if err != nil {
		return cfg, err
	}
	defer func() {
		if f.Close() != nil {
			cfg, resultErr = platformConfig{}, errWebRuntimeConfig
		}
	}()
	after, err := f.Stat()
	if err != nil || !os.SameFile(info, after) {
		return cfg, errWebRuntimeConfig
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRequestBytes+1))
	if err != nil || len(raw) > maxRequestBytes || !uniqueJSON(raw) {
		return cfg, errors.New("invalid platform JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, err
	}
	if len(cfg.LocalPrincipals) < 1 || len(cfg.LocalPrincipals) > 10 {
		return cfg, errors.New("explicit local principals required")
	}
	seen := make(map[auth.Principal]bool)
	for _, p := range cfg.LocalPrincipals {
		if !p.Valid() || seen[p] {
			return cfg, errors.New("invalid local principal")
		}
		seen[p] = true
	}
	cfg.Roots, err = workspace.ValidateRoots(cfg.Roots)
	if err != nil {
		return cfg, err
	}
	configPath, err := filepath.EvalSymlinks(name)
	if err != nil {
		return cfg, err
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return cfg, err
	}
	for _, root := range []string{cfg.Roots.Corpora, cfg.Roots.Workspaces} {
		rootInfo, err := os.Stat(root)
		if err != nil {
			return cfg, err
		}
		for ancestor := filepath.Dir(configPath); ; ancestor = filepath.Dir(ancestor) {
			info, err := os.Stat(ancestor)
			if err != nil {
				return cfg, err
			}
			if os.SameFile(rootInfo, info) {
				return cfg, errors.New("platform configuration must be outside agent-readable roots")
			}
			if filepath.Dir(ancestor) == ancestor {
				break
			}
		}
	}
	return cfg, nil
}

type localCredential struct {
	Principal auth.Principal `json:"principal"`
	Token     string         `json:"login_token"`
}

// Explicit local test credentials, generated once in private platform state.
// Never logs values, never accepts an identity claimed by the HTTP caller, never
// overwrites existing files, and stores only token hashes in the live adapter.
func localLoginAdapter(state string, principals []auth.Principal) (login func(string) (auth.Principal, bool), resultErr error) {
	root, err := os.OpenRoot(state)
	if err != nil {
		return nil, err
	}
	defer func() {
		if root.Close() != nil {
			login, resultErr = nil, errWebRuntimeConfig
		}
	}()
	const name = "local-login.json"
	var credentials []localCredential
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		for _, p := range principals {
			token, err := auth.RandomToken()
			if err != nil {
				return nil, err
			}
			credentials = append(credentials, localCredential{Principal: p, Token: token})
		}
		raw, err := json.Marshal(credentials)
		if err != nil {
			return nil, err
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		_, writeErr := f.Write(raw)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return nil, err
		}
		dir, err := root.Open(".")
		if err != nil {
			return nil, err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return nil, err
		}
	} else {
		if err != nil || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("unsafe local credential file")
		}
		f, err := workspace.OpenRegularRead(root, name)
		if err != nil {
			return nil, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxRequestBytes+1))
		closeErr := f.Close()
		if readErr != nil || closeErr != nil || len(raw) > maxRequestBytes || !uniqueJSON(raw) {
			return nil, errors.New("invalid local credentials")
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&credentials); err != nil {
			return nil, err
		}
	}
	allowed := make(map[auth.Principal]bool)
	for _, p := range principals {
		if !p.Valid() || allowed[p] {
			return nil, errors.New("invalid local principals")
		}
		allowed[p] = true
	}
	if len(credentials) != len(allowed) {
		return nil, errors.New("local identity configuration changed; review credentials manually")
	}
	byToken := make(map[[32]byte]auth.Principal)
	seen := make(map[auth.Principal]bool)
	for _, c := range credentials {
		decoded, err := base64.RawURLEncoding.DecodeString(c.Token)
		if !allowed[c.Principal] || seen[c.Principal] || err != nil || len(decoded) != 32 || len(c.Token) != 43 {
			return nil, errors.New("invalid local credentials")
		}
		key := sha256.Sum256([]byte(c.Token))
		if _, exists := byToken[key]; exists {
			return nil, errors.New("duplicate local credential")
		}
		byToken[key], seen[c.Principal] = c.Principal, true
	}
	return func(token string) (auth.Principal, bool) {
		p, ok := byToken[sha256.Sum256([]byte(token))]
		return p, ok
	}, nil
}
