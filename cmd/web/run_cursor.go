package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

var errInvalidCursor = errors.New("invalid list cursor")
var errExpiredCursor = errors.New("expired list cursor")

type cursorKey [32]byte

// Called under the instance permit on the validated private state directory.
// Do not rotate on restart or silently replace an incomplete/unsafe key file.
func openCursorKey(state string) (key cursorKey, err error) {
	root, err := os.OpenRoot(state)
	if err != nil {
		return key, errWebRuntimeConfig
	}
	defer func() {
		if root.Close() != nil {
			key, err = cursorKey{}, errWebRuntimeConfig
		}
	}()
	const name = "list-cursor.key"
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		rand.Read(key[:])
		_, werr := f.Write(key[:])
		if errors.Join(werr, f.Sync(), f.Close()) != nil {
			return cursorKey{}, errWebRuntimeConfig
		}
		dir, e := root.Open(".")
		if e != nil {
			return cursorKey{}, errWebRuntimeConfig
		}
		if errors.Join(dir.Sync(), dir.Close()) != nil {
			return cursorKey{}, errWebRuntimeConfig
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return cursorKey{}, errWebRuntimeConfig
	}
	f, err = workspace.OpenRegularRead(root, name)
	if err != nil {
		return cursorKey{}, errWebRuntimeConfig
	}
	defer func() {
		if f.Close() != nil {
			key, err = cursorKey{}, errWebRuntimeConfig
		}
	}()
	info, e := f.Stat()
	if e != nil || info.Mode().Perm()&0077 != 0 || info.Size() != int64(len(key)) {
		return cursorKey{}, errWebRuntimeConfig
	}
	if _, e := io.ReadFull(f, key[:]); e != nil {
		return cursorKey{}, errWebRuntimeConfig
	}
	return key, nil
}

type runCursor struct {
	storage.RunPosition
	Expires int64 `json:"e"`
}

// Claims contain no delimiter bytes. Scope is authenticated, not stored in the
// URL; signatures are neither a login credential nor proof of current access.
func (k cursorKey) tag(op string, p auth.Principal, sid string, raw []byte) []byte {
	mac := hmac.New(sha256.New, k[:])
	io.WriteString(mac, op+"\x00"+p.TenantID+"\x00"+p.UserID+"\x00"+sid+"\x00")
	mac.Write(raw)
	return mac.Sum(nil)
}
func (k cursorKey) seal(op string, p auth.Principal, sid string, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(append(raw, k.tag(op, p, sid, raw)...)), nil
}
func (k cursorKey) open(op string, p auth.Principal, sid, token string, v any) error {
	if len(token) > 512 || strings.ContainsAny(token, "\r\n") {
		return errInvalidCursor
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(b) <= sha256.Size {
		return errInvalidCursor
	}
	raw, tag := b[:len(b)-sha256.Size], b[len(b)-sha256.Size:]
	if !hmac.Equal(tag, k.tag(op, p, sid, raw)) || json.Unmarshal(raw, v) != nil {
		return errInvalidCursor
	}
	canonical, _ := json.Marshal(v)
	if !bytes.Equal(canonical, raw) {
		return errInvalidCursor
	}
	return nil
}
func (k cursorKey) encode(p auth.Principal, sid string, c runCursor) (string, error) {
	return k.seal("listRuns:v1", p, sid, c)
}
func (k cursorKey) decode(p auth.Principal, sid, token string, now time.Time) (runCursor, error) {
	var c runCursor
	if k.open("listRuns:v1", p, sid, token, &c) != nil || !c.Valid() || c.Expires <= 0 {
		return runCursor{}, errInvalidCursor
	}
	if c.Expires <= now.Unix() {
		return runCursor{}, errExpiredCursor
	}
	return c, nil
}
