package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func claudeCredJSON(access, refresh string, expires time.Time) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":%q,"expiresAt":%d,"subscriptionType":"team"},"other":1}`,
		access, refresh, expires.UnixMilli())
}

// fakeTokenEndpoint answers refreshes: `ok` maps a refresh token to the pair it is exchanged for; any other
// token is refused as a real endpoint would. It counts the requests.
func fakeTokenEndpoint(t *testing.T, ok map[string]string) *int {
	t.Helper()
	old := tokenClient
	t.Cleanup(func() { tokenClient = old })
	calls := 0
	tokenClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.String() != claudeTokenURL || body["grant_type"] != "refresh_token" || body["client_id"] != claudeClientID {
			t.Errorf("unexpected request %s %v", r.URL, body)
		}
		next, found := ok[body["refresh_token"]]
		if !found {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Header: http.Header{}}, nil
		}
		resp := fmt.Sprintf(`{"access_token":"a-%s","refresh_token":%q,"expires_in":28800,"scope":"user:inference user:profile"}`, next, next)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(resp)), Header: http.Header{}}, nil
	})}
	return &calls
}

func withLiveClaude(t *testing.T, s Snapshot) {
	t.Helper()
	old := captureLiveClaude
	t.Cleanup(func() { captureLiveClaude = old })
	captureLiveClaude = func() (Snapshot, error) { return s, nil }
}

func putClaude(t *testing.T, m *Meta, name, id, cred string) {
	t.Helper()
	n, err := blobPut("claude/"+name, Snapshot{"file": cred, "oauthAccount": `{"emailAddress":"x@y.com"}`})
	if err != nil {
		t.Fatal(err)
	}
	if m.Profiles[name] == nil {
		m.Profiles[name] = map[string]ToolEntry{}
	}
	m.Profiles[name]["claude"] = ToolEntry{Chunks: n, ID: id}
}

func savedTokens(t *testing.T, name string) claudeTokens {
	t.Helper()
	m, err := loadMeta()
	if err != nil {
		t.Fatal(err)
	}
	s, err := blobGet("claude/"+name, m.Profiles[name]["claude"].Chunks)
	if err != nil {
		t.Fatal(err)
	}
	return readClaudeTokens(s["file"])
}

func TestNewTokensKeepTheRestOfTheCredential(t *testing.T) {
	cred := claudeCredJSON("old", "r1", time.Now().Add(-time.Hour))
	exp := time.Now().Add(8 * time.Hour).UnixMilli()
	out, err := withClaudeTokens(cred, claudeTokens{"new", "r2", exp}, []string{"user:inference"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readClaudeTokens(out); got.Access != "new" || got.Refresh != "r2" || got.Expires != exp {
		t.Fatalf("tokens: %+v", got)
	}
	if !strings.Contains(out, `"subscriptionType":"team"`) || !strings.Contains(out, `"other":1`) || !strings.Contains(out, `"scopes":["user:inference"]`) {
		t.Fatalf("other fields lost: %s", out)
	}
}

func TestExpiredSavedClaudeLoginIsRefreshedAndEveryCopyUpdated(t *testing.T) {
	m := resetState(t)
	expired := time.Now().Add(-time.Hour)
	putClaude(t, m, "team2", "u2:org", claudeCredJSON("a1", "r-old", expired))
	putClaude(t, m, backupName, "u2:org", claudeCredJSON("a1", "r-old", expired))                  // a copy of the same token
	putClaude(t, m, "other", "u2:org", claudeCredJSON("a9", "r-other", time.Now().Add(time.Hour))) // the same account, another login
	putClaude(t, m, "live", "u1:org", claudeCredJSON("a3", "r-live", expired))
	putClaude(t, m, "dead", "u4:org", claudeCredJSON("a4", "r-dead", expired))
	if err := saveMeta(m); err != nil {
		t.Fatal(err)
	}
	// Claude Code holds r-live (its own copy of the "live" profile): that one must never be refreshed.
	withLiveClaude(t, Snapshot{"file": claudeCredJSON("a3", "r-live", expired)})
	calls := fakeTokenEndpoint(t, map[string]string{"r-old": "r-new", "r-live": "r-stolen"})

	m, _ = loadMeta()
	revoked := refreshSavedClaude(m, []string{"team2", "other", "live", "dead"})

	if got := savedTokens(t, "team2"); got.Refresh != "r-new" || got.Access != "a-r-new" || got.expiresSoon() {
		t.Fatalf("team2 not refreshed: %+v", got)
	}
	if got := savedTokens(t, backupName); got.Refresh != "r-new" {
		t.Fatalf("the backup copy of the old token wasn't updated: %+v", got)
	}
	if got := savedTokens(t, "other"); got.Refresh != "r-other" {
		t.Fatalf("a login whose token is still valid was touched: %+v", got)
	}
	if got := savedTokens(t, "live"); got.Refresh != "r-live" {
		t.Fatalf("the token Claude Code holds was refreshed: %+v", got)
	}
	if !revoked["dead"] || revoked["team2"] || len(revoked) != 1 {
		t.Fatalf("revoked: %v", revoked)
	}
	if *calls != 2 { // team2 and dead
		t.Fatalf("token requests: %d", *calls)
	}
	// Refreshed now: the next round asks for nothing.
	m, _ = loadMeta()
	refreshSavedClaude(m, []string{"team2"})
	if *calls != 2 {
		t.Fatalf("a fresh login was refreshed again (%d requests)", *calls)
	}
}

func TestNothingIsRefreshedWhenTheLiveLoginCantBeRead(t *testing.T) {
	m := resetState(t)
	putClaude(t, m, "team2", "u2:org", claudeCredJSON("a1", "r-old", time.Now().Add(-time.Hour)))
	_ = saveMeta(m)
	old := captureLiveClaude
	defer func() { captureLiveClaude = old }()
	captureLiveClaude = func() (Snapshot, error) { return nil, fmt.Errorf("keychain locked") }
	calls := fakeTokenEndpoint(t, map[string]string{"r-old": "r-new"})
	m, _ = loadMeta()
	refreshSavedClaude(m, []string{"team2"})
	if *calls != 0 || savedTokens(t, "team2").Refresh != "r-old" {
		t.Fatal("refreshed without knowing which token Claude Code holds")
	}
}

func TestProfilesLockIsExclusiveAndReleased(t *testing.T) {
	resetState(t)
	unlock, ok := lockProfiles(0)
	if !ok {
		t.Fatal("first lock failed")
	}
	if _, ok := lockProfiles(150 * time.Millisecond); ok {
		t.Fatal("the lock was taken twice")
	}
	unlock()
	unlock2, ok := lockProfiles(0)
	if !ok {
		t.Fatal("lock not released")
	}
	unlock2()
}

func TestClaudeUsageSaysWhyTheProviderRefusedTheLogin(t *testing.T) {
	old := usageClient
	defer func() { usageClient = old }()
	usageClient = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		body := `{"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."}}`
		return &http.Response{StatusCode: 403, Status: "403 Forbidden", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	u := claudeUsage(Snapshot{"keychain": claudeCredJSON("tok", "r", time.Now().Add(time.Hour))})
	if u.known() || !strings.Contains(u.Problem, "not allowed for this organization") {
		t.Fatalf("got %+v", u)
	}
}

func TestAddingAnAccountKeepsTheCurrentLoginAsItIsNow(t *testing.T) {
	m := resetState(t)
	// [main] was saved a while ago; Codex has refreshed its tokens since.
	writeFile(t, codexAuthPath(), codexAuth("a@x.com", "plus", "accA"))
	if err := cmdSave([]string{"main", "codex"}); err != nil {
		t.Fatal(err)
	}
	fresh := strings.Replace(codexAuth("a@x.com", "plus", "accA"), `"r-accA"`, `"r-fresh"`, 1)
	writeFile(t, codexAuthPath(), fresh)
	m, _ = loadMeta()
	fakeLogin(t, true)
	if err := addAccount(m, codexTool{}); err != nil {
		t.Fatal(err)
	}
	m, _ = loadMeta()
	s, err := blobGet("codex/main", m.Profiles["main"]["codex"].Chunks)
	if err != nil || s["auth"] != fresh {
		t.Fatalf("[main] kept the old login (%v): %s", err, s["auth"])
	}
}

func codexAuthWith(account, access, refresh string, exp time.Time) string {
	tok := fakeJWT(map[string]interface{}{"exp": exp.Unix()})
	_ = access
	return fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"id_token":%q,"access_token":%q,"refresh_token":%q,"account_id":%q},"last_refresh":"2026-10-22T12:00:00Z"}`,
		fakeJWT(map[string]interface{}{"email": account + "@x.com"}), tok, refresh, account)
}

func TestCodexLimitsComeFromTheProviderWithFreeResets(t *testing.T) {
	t.Setenv("AISW_OFFLINE", "")
	old := usageClient
	defer func() { usageClient = old }()
	usageClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != codexUsageURL || r.Header.Get("ChatGPT-Account-Id") != "accR" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("unexpected request %s %v", r.URL, r.Header)
		}
		body := `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000,"reset_at":4102444800},
			"secondary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_at":4102876800}},"rate_limit_reset_credits":{"available_count":2}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	u := usageFor(codexTool{}, Snapshot{"auth": codexAuthWith("accR", "", "r1", time.Now().Add(time.Hour))})
	if u.FiveHour != 12 || u.Week != 40 || u.WeekReset.Year() != 2100 || u.ResetCredits != 2 {
		t.Fatalf("got %+v", u)
	}
	if j := toUsageJSON(u); j.ResetCredits != 2 {
		t.Fatalf("json: %+v", j)
	}
	// An expired login isn't sent: the logs answer instead (none here).
	if u := usageFor(codexTool{}, Snapshot{"auth": codexAuthWith("accR", "", "r1", time.Now().Add(-time.Hour))}); u.known() {
		t.Fatalf("expired login used: %+v", u)
	}
}

func TestExpiredSavedCodexLoginIsRefreshed(t *testing.T) {
	m := resetState(t)
	put := func(name, auth string) {
		n, err := blobPut("codex/"+name, Snapshot{"auth": auth})
		if err != nil {
			t.Fatal(err)
		}
		if m.Profiles[name] == nil {
			m.Profiles[name] = map[string]ToolEntry{}
		}
		m.Profiles[name]["codex"] = ToolEntry{Chunks: n, ID: name}
	}
	put("rasim", codexAuthWith("accR", "", "r-old", time.Now().Add(-time.Hour)))
	put("main", codexAuthWith("accM", "", "r-live", time.Now().Add(-time.Hour)))
	_ = saveMeta(m)
	writeFile(t, codexAuthPath(), codexAuthWith("accM", "", "r-live", time.Now().Add(-time.Hour)))
	old := tokenClient
	defer func() { tokenClient = old }()
	calls := 0
	tokenClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.String() != codexTokenURL || body["client_id"] != codexClientID || body["refresh_token"] != "r-old" {
			t.Errorf("unexpected refresh %s %v", r.URL, body)
		}
		resp := fmt.Sprintf(`{"id_token":"i2","access_token":%q,"refresh_token":"r-new"}`, fakeJWT(map[string]interface{}{"exp": time.Now().Add(10 * 24 * time.Hour).Unix()}))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(resp)), Header: http.Header{}}, nil
	})}
	m, _ = loadMeta()
	refreshSaved(m, codexRefresher, []string{"rasim", "main"})
	m, _ = loadMeta()
	s, _ := blobGet("codex/rasim", m.Profiles["rasim"]["codex"].Chunks)
	got := readCodexTokens(s)
	if got.Refresh != "r-new" || got.expiresSoon() || !strings.Contains(s["auth"], `"auth_mode":"chatgpt"`) || strings.Contains(s["auth"], "2026-10-22") {
		t.Fatalf("rasim not refreshed: %s", s["auth"])
	}
	if calls != 1 { // never the login Codex is using
		t.Fatalf("refresh requests: %d", calls)
	}
}
