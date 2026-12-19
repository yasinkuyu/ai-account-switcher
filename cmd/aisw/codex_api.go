package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"
)

// Codex limits from the endpoint Codex's own /status reads, with that account's saved login, so an account
// shows its limits even before Codex has run with it. The session logs stay the fallback (offline, or a
// login the endpoint refuses). Saved logins whose access token has run out are refreshed as Codex does it
// (see refresh.go for the rules that keep that safe).

var (
	codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"
	codexTokenURL = "https://auth.openai.com/oauth/token"
)

const codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

type codexAuthTokens struct {
	Access, Refresh, Account string
	Expires                  time.Time // zero = unknown
}

func readCodexTokens(s Snapshot) codexAuthTokens {
	var a struct {
		Tokens struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
	}
	_ = json.Unmarshal([]byte(s["auth"]), &a)
	t := codexAuthTokens{Access: a.Tokens.Access, Refresh: a.Tokens.Refresh, Account: a.Tokens.Account}
	if exp, ok := jwtClaims(t.Access)["exp"].(float64); ok {
		t.Expires = time.Unix(int64(exp), 0)
	}
	return t
}

func (t codexAuthTokens) expiresSoon() bool {
	return !t.Expires.IsZero() && t.Expires.Before(time.Now().Add(time.Minute))
}

// codexAPIUsage reads the limits of the login in `s` from the provider; ok is false when it gave none
// (no network, an expired or refused login), with the provider's reason in Problem when it refused it.
func codexAPIUsage(s Snapshot) (usageInfo, bool) {
	u := usageInfo{FiveHour: -1, Week: -1}
	t := readCodexTokens(s)
	if os.Getenv("AISW_OFFLINE") != "" || t.Access == "" || t.expiresSoon() {
		return u, false
	}
	req, _ := http.NewRequest("GET", codexUsageURL, nil)
	req.Header.Set("Authorization", "Bearer "+t.Access)
	if t.Account != "" {
		req.Header.Set("ChatGPT-Account-Id", t.Account)
	}
	resp, err := usageClient.Do(req)
	if err != nil {
		return u, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Detail string `json:"detail"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		u.Problem = e.Error.Message
		if u.Problem == "" {
			u.Problem = e.Detail
		}
		if u.Problem == "" {
			u.Problem = resp.Status
		}
		return u, false
	}
	if resp.StatusCode != 200 {
		return u, false
	}
	type window struct {
		Used    *float64 `json:"used_percent"`
		ResetAt int64    `json:"reset_at"`
		Seconds int64    `json:"limit_window_seconds"`
	}
	var d struct {
		RateLimit *struct {
			Primary   *window `json:"primary_window"`
			Secondary *window `json:"secondary_window"`
		} `json:"rate_limit"`
		ResetCredits *struct {
			Available int `json:"available_count"`
		} `json:"rate_limit_reset_credits"`
	}
	if json.NewDecoder(resp.Body).Decode(&d) != nil || d.RateLimit == nil {
		return u, false
	}
	// The windows by their length: the 5-hour one and the week, whichever slot each comes in.
	for _, w := range []*window{d.RateLimit.Primary, d.RateLimit.Secondary} {
		if w == nil || w.Used == nil {
			continue
		}
		reset := time.Time{}
		if w.ResetAt > 0 {
			reset = time.Unix(w.ResetAt, 0)
		}
		if w.Seconds >= 6*86_400 {
			u.Week, u.WeekReset = *w.Used, reset
		} else {
			u.FiveHour, u.FiveReset = *w.Used, reset
		}
	}
	if d.ResetCredits != nil {
		u.ResetCredits = d.ResetCredits.Available
	}
	return u, u.known()
}

// refreshCodexLogin asks for new tokens with a saved refresh token. It changes nothing on disk.
func refreshCodexLogin(rt string) (map[string]string, error) {
	body, _ := json.Marshal(map[string]string{"client_id": codexClientID, "grant_type": "refresh_token", "refresh_token": rt, "scope": "openid profile email"})
	req, _ := http.NewRequest("POST", codexTokenURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := tokenClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 400 || resp.StatusCode == 401 {
		return nil, errLoginRevoked
	}
	if resp.StatusCode != 200 {
		return nil, errors.New(resp.Status)
	}
	var r struct {
		ID      string `json:"id_token"`
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || r.Access == "" {
		return nil, errors.New("unexpected answer from the token endpoint")
	}
	out := map[string]string{"access_token": r.Access}
	if r.ID != "" {
		out["id_token"] = r.ID
	}
	if r.Refresh != "" {
		out["refresh_token"] = r.Refresh
	}
	return out, nil
}

// withCodexTokens returns auth.json with new tokens and refresh time, every other field kept.
func withCodexTokens(auth string, nt map[string]string) (string, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(auth), &all); err != nil {
		return "", err
	}
	var tok map[string]interface{}
	if err := json.Unmarshal(all["tokens"], &tok); err != nil || tok == nil {
		return "", errors.New("no Codex login in the saved credential")
	}
	for k, v := range nt {
		tok[k] = v
	}
	b, err := json.Marshal(tok)
	if err != nil {
		return "", err
	}
	all["tokens"] = b
	all["last_refresh"], _ = json.Marshal(time.Now().UTC().Format(time.RFC3339Nano))
	out, err := json.Marshal(all)
	return string(out), err
}

var codexRefresher = refresher{
	tool:         "codex",
	live:         func() (Snapshot, error) { return codexTool{}.Capture(false) },
	refreshToken: func(s Snapshot) string { return readCodexTokens(s).Refresh },
	expiresSoon:  func(s Snapshot) bool { return readCodexTokens(s).expiresSoon() },
	refresh: func(rt string) (func(Snapshot) (Snapshot, error), error) {
		nt, err := refreshCodexLogin(rt)
		if err != nil {
			return nil, err
		}
		return func(s Snapshot) (Snapshot, error) {
			v, err := withCodexTokens(s["auth"], nt)
			if err != nil {
				return nil, err
			}
			upd := copySnap(s)
			upd["auth"] = v
			return upd, nil
		}, nil
	},
}
