package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Saved Claude and Codex logins whose access token has run out are refreshed for `status --json --saved`,
// the way the tool refreshes its own, and the new tokens are written back into the saved profile. Their limits
// then keep coming without switching to them.
//
// A refresh rotates the refresh token: the old one stops working at once. So:
//   - a profile holding the same refresh token as the live login is never refreshed (that would sign
//     the tool out);
//   - every saved copy of the old token (the `_previous` backup included) gets the new one;
//   - refreshing and switching take the same lock, so a switch never copies a login while it changes.

var claudeTokenURL = "https://platform.claude.com/v1/oauth/token"

const claudeClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"

var tokenClient = &http.Client{Timeout: 10 * time.Second}

// captureLiveClaude reads the login Claude Code is using now (a test replaces it).
var captureLiveClaude = func() (Snapshot, error) { return claudeTool{}.Capture(false) }

// errLoginRevoked: the provider refused the refresh token; the account has to be signed in again.
var errLoginRevoked = errors.New("login no longer valid")

type claudeTokens struct {
	Access, Refresh string
	Expires         int64 // ms since 1970, 0 = unknown
}

// claudeCred is the credential JSON aisw reads limits with: the Keychain item's, else the file's.
func claudeCred(s Snapshot) string {
	if v := s["keychain"]; v != "" {
		return v
	}
	return s["file"]
}

func readClaudeTokens(cred string) claudeTokens {
	var c struct {
		O struct {
			Access  string `json:"accessToken"`
			Refresh string `json:"refreshToken"`
			Expires int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	_ = json.Unmarshal([]byte(cred), &c)
	return claudeTokens{c.O.Access, c.O.Refresh, c.O.Expires}
}

// expiresSoon: the access token has run out or will within a minute.
func (t claudeTokens) expiresSoon() bool {
	return t.Expires > 0 && time.UnixMilli(t.Expires).Before(time.Now().Add(time.Minute))
}

// refreshClaudeLogin asks for new tokens with the saved refresh token. It changes nothing on disk.
func refreshClaudeLogin(refresh string) (claudeTokens, []string, error) {
	body, _ := json.Marshal(map[string]string{"grant_type": "refresh_token", "refresh_token": refresh, "client_id": claudeClientID})
	req, _ := http.NewRequest("POST", claudeTokenURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := tokenClient.Do(req)
	if err != nil {
		return claudeTokens{}, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 400 || resp.StatusCode == 401 {
		return claudeTokens{}, nil, errLoginRevoked
	}
	if resp.StatusCode != 200 {
		return claudeTokens{}, nil, errors.New(resp.Status)
	}
	var r struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || r.Access == "" {
		return claudeTokens{}, nil, errors.New("unexpected answer from the token endpoint")
	}
	t := claudeTokens{Access: r.Access, Refresh: r.Refresh}
	if t.Refresh == "" {
		t.Refresh = refresh // not rotated
	}
	if r.Expires > 0 {
		t.Expires = time.Now().Add(time.Duration(r.Expires) * time.Second).UnixMilli()
	}
	return t, strings.Fields(r.Scope), nil
}

// withClaudeTokens returns the credential JSON with new tokens, every other field kept.
func withClaudeTokens(cred string, t claudeTokens, scopes []string) (string, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cred), &all); err != nil {
		return "", err
	}
	var o map[string]interface{}
	if err := json.Unmarshal(all["claudeAiOauth"], &o); err != nil || o == nil {
		return "", errors.New("no Claude login in the saved credential")
	}
	o["accessToken"], o["refreshToken"] = t.Access, t.Refresh
	if t.Expires > 0 {
		o["expiresAt"] = t.Expires
	}
	if len(scopes) > 0 {
		o["scopes"] = scopes
	}
	b, err := json.Marshal(o)
	if err != nil {
		return "", err
	}
	all["claudeAiOauth"] = b
	out, err := json.Marshal(all)
	return string(out), err
}

// refresher is how one tool's saved logins are refreshed.
type refresher struct {
	tool string
	// live reads the login the tool is using now.
	live func() (Snapshot, error)
	// refreshToken and expiresSoon read a snapshot.
	refreshToken func(Snapshot) string
	expiresSoon  func(Snapshot) bool
	// refresh exchanges a refresh token for new ones and returns how to write them into a snapshot.
	refresh func(refresh string) (func(Snapshot) (Snapshot, error), error)
}

var claudeRefresher = refresher{
	tool:         "claude",
	live:         func() (Snapshot, error) { return captureLiveClaude() },
	refreshToken: func(s Snapshot) string { return readClaudeTokens(claudeCred(s)).Refresh },
	expiresSoon:  func(s Snapshot) bool { return readClaudeTokens(claudeCred(s)).expiresSoon() },
	refresh: func(rt string) (func(Snapshot) (Snapshot, error), error) {
		nt, scopes, err := refreshClaudeLogin(rt)
		if err != nil {
			return nil, err
		}
		return func(s Snapshot) (Snapshot, error) {
			upd := copySnap(s)
			for _, k := range []string{"keychain", "file"} {
				if upd[k] == "" {
					continue
				}
				v, err := withClaudeTokens(upd[k], nt, scopes)
				if err != nil {
					return nil, err
				}
				upd[k] = v
			}
			return upd, nil
		}, nil
	},
}

func copySnap(s Snapshot) Snapshot {
	out := Snapshot{}
	for k, v := range s {
		out[k] = v
	}
	return out
}

// refreshSavedClaude refreshes the saved Claude logins of `profiles` whose access token has run out.
func refreshSavedClaude(m *Meta, profiles []string) map[string]bool {
	return refreshSaved(m, claudeRefresher, profiles)
}

// refreshSaved refreshes the saved logins of `profiles` whose access token has run out, and returns the
// profiles whose login the provider refused. Called with the lock held and a freshly loaded m.
func refreshSaved(m *Meta, r refresher, profiles []string) (revoked map[string]bool) {
	revoked = map[string]bool{}
	live, err := r.live()
	if err != nil {
		return // can't tell which token the tool holds: refresh nothing
	}
	liveRefresh := ""
	if live != nil {
		liveRefresh = r.refreshToken(live)
	}
	changed := false
	for _, name := range profiles {
		e, ok := m.Profiles[name][r.tool]
		if !ok {
			continue
		}
		snap, err := blobGet(r.tool+"/"+name, e.Chunks)
		if err != nil {
			continue
		}
		old := r.refreshToken(snap)
		if old == "" || !r.expiresSoon(snap) || old == liveRefresh {
			continue
		}
		apply, err := r.refresh(old)
		if errors.Is(err, errLoginRevoked) {
			revoked[name] = true
			continue
		}
		if err != nil {
			continue
		}
		// Every saved copy of the old refresh token takes the new one: the old one no longer works.
		for other, ts := range m.Profiles {
			oe, ok := ts[r.tool]
			if !ok {
				continue
			}
			s := snap
			if other != name {
				if s, err = blobGet(r.tool+"/"+other, oe.Chunks); err != nil || r.refreshToken(s) != old {
					continue
				}
			}
			upd, err := apply(s)
			if err != nil {
				continue
			}
			n, err := blobPut(r.tool+"/"+other, upd)
			if err != nil {
				n, err = blobPut(r.tool+"/"+other, upd) // the old token is gone: try once more before giving up
			}
			if err != nil {
				continue
			}
			oe.Chunks = n
			m.Profiles[other][r.tool] = oe
			changed = true
		}
	}
	if changed {
		_ = saveMeta(m)
	}
	return revoked
}

// lockProfiles takes aisw's lock on the saved logins, waiting up to `wait`. A lock left by a process that
// died is taken over after two minutes. The returned function releases it.
func lockProfiles(wait time.Duration) (func(), bool) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return func() {}, false
	}
	path := filepath.Join(stateDir(), "profiles.lock")
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, true
		}
		if !errors.Is(err, fs.ErrExist) {
			return func() {}, false
		}
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > 2*time.Minute {
			os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return func() {}, false
		}
		time.Sleep(100 * time.Millisecond)
	}
}
