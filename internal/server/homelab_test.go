package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-alerts/internal/config"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// homelabLinks starts Alerts behind a fake Core whose pcx_<who>_<scope> tokens
// act for alice@ (an admin of Core) or bob@ (a member), with Pocket Insights
// as the acting app.
func homelabLinks(t *testing.T) *app {
	t.Helper()
	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/auth/introspect" {
			io.WriteString(w, `{}`)
			return
		}
		var in struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		parts := strings.SplitN(strings.TrimPrefix(in.Token, "pcx_"), "_", 2)
		if len(parts) != 2 {
			io.WriteString(w, `{"active":false}`)
			return
		}
		scope := map[string]string{"homelab": scopeHomelab, "export": core.ScopeMoveExport, "read": "alerts:read", "day": "pocket:day"}[parts[1]]
		role := map[string]string{"alice": "admin"}[parts[0]]
		if role == "" {
			role = "member"
		}
		email := parts[0] + "@example.com"
		fmt.Fprintf(w, `{"active":true,"kind":"delegated","scope":%q,"audience":"alerts","user":{"id":1,"sub":%q,"email":%q,"name":%q,"role":%q},"app":{"id":9,"slug":"insights","name":"Pocket Insights"}}`, scope, email, email, parts[0], role)
	}))
	t.Cleanup(coreSrv.Close)
	return newApp(t, func(c *config.Config) { c.CoreURL = coreSrv.URL })
}

func TestHomelabAdminRead(t *testing.T) {
	a := homelabLinks(t)
	ctx := context.Background()
	db := a.st.DB
	mustExec := func(q string, args ...any) int64 {
		res, err := db.ExecContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	appSrc := mustExec(`INSERT INTO sources (user_id, name, kind, push_key, app_slug) VALUES (?, 'Pocket Monitoring', 'app', 'k1', 'monitoring')`, a.ids["Alice"])
	pushSrc := mustExec(`INSERT INTO sources (user_id, name, kind, push_key) VALUES (?, 'pocket-backups', 'push', 'k2')`, a.ids["Alice"])
	bobSrc := mustExec(`INSERT INTO sources (user_id, name, kind, push_key) VALUES (?, 'Bob personal', 'push', 'k3')`, a.ids["Bob"])
	ins := func(uid, src int64, at string, prio, count int) {
		mustExec(`INSERT INTO alerts (user_id, source_id, source_name, title, body, priority, count, received_at, last_seen_at, click_url)
			VALUES (?, ?, 'x', 'SECRET-MARKER title', 'SECRET-MARKER body', ?, ?, ?, ?, 'https://SECRET-MARKER.example')`, uid, src, prio, count, at, at)
	}
	day := "2026-11-20"
	ins(a.ids["Alice"], appSrc, day+"T10:00:00Z", 5, 3)
	ins(a.ids["Alice"], appSrc, day+"T11:00:00Z", 3, 1)
	ins(a.ids["Alice"], pushSrc, day+"T12:00:00Z", 4, 1)
	ins(a.ids["Bob"], bobSrc, day+"T12:00:00Z", 5, 1)

	code, body := a.raw("pcx_alice_homelab", "GET", "/api/v1/pocket/homelab?since=2026-11-01", "", nil)
	if code != 200 {
		t.Fatalf("admin: %d %s", code, body)
	}
	if strings.Contains(string(body), "SECRET-MARKER") || strings.Contains(string(body), "Bob") || strings.Contains(string(body), "example.com") {
		t.Fatalf("private text left: %s", body)
	}
	var rep struct {
		SchemaVersion string            `json:"schema_version"`
		App           string            `json:"app"`
		Complete      bool              `json:"complete"`
		Since         string            `json:"since"`
		Metrics       map[string]string `json:"metrics"`
		Days          []homelabDay      `json:"days"`
		Events        []homelabEvent    `json:"events"`
	}
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.SchemaVersion != "1" || rep.App != "alerts" || !rep.Complete || rep.Since != "2026-11-01" || rep.Metrics["alerts_critical"] == "" {
		t.Fatalf("report %+v", rep)
	}
	got := map[string]float64{}
	for _, d := range rep.Days {
		got[d.Target+"/"+d.Metric] += d.Value
	}
	if got["monitoring/alerts"] != 4 || got["monitoring/alerts_critical"] != 3 || got["backups/alerts"] != 1 || got["backups/alerts_critical"] != 0 || len(got) != 3 {
		t.Fatalf("days %+v", got)
	}
	if len(rep.Events) != 3 || rep.Events[0].Detail != "high" || rep.Events[0].Target != "backups" || rep.Events[2].Detail != "urgent" {
		t.Fatalf("events %+v", rep.Events)
	}

	// A member of Core, even holding the scope, gets nothing.
	if code, _ := a.raw("pcx_bob_homelab", "GET", "/api/v1/pocket/homelab", "", nil); code != 403 {
		t.Fatalf("member: %d", code)
	}
	// Other scopes never reach it.
	for _, tok := range []string{"pcx_alice_export", "pcx_alice_read", "pcx_alice_day"} {
		if code, _ := a.raw(tok, "GET", "/api/v1/pocket/homelab", "", nil); code != 403 {
			t.Fatalf("%s reached the homelab route: %d", tok, code)
		}
	}
	// The homelab scope reaches nothing else.
	for _, p := range []string{"/api/v1/alerts", "/api/v1/export.json", "/api/v1/pocket/day/2026-11-20", "/api/v1/sources"} {
		if code, _ := a.raw("pcx_alice_homelab", "GET", p, "", nil); code != 403 {
			t.Fatalf("homelab scope reached %s: %d", p, code)
		}
	}
	// Signed in here: an admin may read it, a member may not.
	if code, _, _ := a.call(a.alice, "GET", "/api/v1/pocket/homelab", nil); code != 200 {
		t.Fatalf("admin session: %d", code)
	}
	if code, _, _ := a.call(a.bob, "GET", "/api/v1/pocket/homelab", nil); code != 403 {
		t.Fatalf("member session: %d", code)
	}
	if code, _ := a.raw("pcx_alice_homelab", "GET", "/api/v1/pocket/homelab?since=yesterday", "", nil); code != 400 {
		t.Fatalf("bad since: %d", code)
	}
}

func TestHomelabTarget(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"money", "Anything"}: "money", {"", "pocket-money"}: "money", {"", "Pocket Money"}: "money",
		{"", "NAS disk"}: "", {"", "pocket"}: "",
	} {
		if got := homelabTarget(in[0], in[1]); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
}
