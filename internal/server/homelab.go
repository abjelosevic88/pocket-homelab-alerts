package server

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Server-wide read for admins (docs/homelab.md in pocket-homelab-core):
// GET /api/v1/pocket/homelab under the admin-only link scope
// homelab:admin-read, for Pocket Insights' homelab views. Pocket Core issues
// that scope only for an admin; linkUser checks the introspected role too.
//
// What it counts: the alerts that came into **admins'** inboxes (the box's
// own alerts are routed to its admins). A member's inbox is their own and
// stays out. Only the source's name, the importance and the time leave:
// never a title, body, tag, click address or anyone's name or address.

const (
	scopeHomelab  = "homelab:admin-read"
	homelabPath   = "/api/v1/pocket/homelab"
	homelabSchema = "1"
	homelabMaxEv  = 2000
)

var homelabOffer = struct{ Scope, Name, Description string }{
	scopeHomelab, "Read this box's alert counts (admins only)",
	"How many alerts came into the admins' inboxes per day and source, and how urgent they were. Box-wide counts for admins only: no alert text and nothing from members' own inboxes.",
}

type homelabDay struct {
	Day    string  `json:"day"`
	Target string  `json:"target"`
	Name   string  `json:"name"`
	Metric string  `json:"metric"`
	Value  float64 `json:"value"`
}

type homelabEvent struct {
	At     string  `json:"at"`
	Target string  `json:"target"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Value  float64 `json:"value"`
	Detail string  `json:"detail"`
	URL    string  `json:"url,omitempty"`
}

var priorityWord = map[int]string{1: "min", 2: "low", 3: "default", 4: "high", 5: "urgent"}

var podSlug = regexp.MustCompile(`^(?:pocket[- ])?([a-z][a-z0-9]{1,30})$`)

// homelabTarget guesses the Pocket app a source is about: an app source
// names its slug; otherwise a name like "pocket-money" or "Pocket Money".
// Anything else is left for the reader to map by name.
func homelabTarget(appSlug, name string) string {
	if appSlug != "" {
		return appSlug
	}
	n := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(n, "pocket-") || strings.HasPrefix(n, "pocket ") {
		if m := podSlug.FindStringSubmatch(n); m != nil {
			return m[1]
		}
	}
	return ""
}

func (s *Server) handleHomelab(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	// On a link token linkUser has already checked Core's role; a person
	// signed in here must be an admin of Alerts.
	if u == nil || (linkApp(r.Context()) == "" && u.Role != "admin") {
		writeErr(w, http.StatusForbidden, "admins only")
		return
	}
	now := time.Now().UTC()
	since := now.AddDate(0, 0, -90)
	if v := strings.TrimSpace(r.URL.Query().Get("since")); v != "" {
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "since: YYYY-MM-DD")
			return
		}
		since = t
	}
	if min := now.AddDate(0, 0, -400); since.Before(min) {
		since = min
	}
	sinceStamp := since.Format("2006-01-02")
	ctx := r.Context()
	rows, err := s.store.DB.QueryContext(ctx, `
		SELECT a.id, a.received_at, a.priority, a.count, COALESCE(src.name, a.source_name), COALESCE(src.app_slug, '')
		FROM alerts a
		JOIN users u ON u.id = a.user_id AND u.role = 'admin'
		LEFT JOIN sources src ON src.id = a.source_id
		WHERE a.received_at >= ?
		ORDER BY a.received_at DESC, a.id DESC`, sinceStamp)
	if err != nil {
		s.fail(w, err, "homelab")
		return
	}
	defer rows.Close()
	type key struct{ day, target, name, metric string }
	sums := map[key]float64{}
	order := []key{}
	add := func(k key, v float64) {
		if _, ok := sums[k]; !ok {
			order = append(order, k)
		}
		sums[k] += v
	}
	events := []homelabEvent{}
	complete := true
	for rows.Next() {
		var id int64
		var at, name, slug string
		var prio, count int
		if err := rows.Scan(&id, &at, &prio, &count, &name, &slug); err != nil {
			s.fail(w, err, "homelab")
			return
		}
		if len(at) < 10 {
			continue
		}
		if count < 1 {
			count = 1
		}
		target := homelabTarget(slug, name)
		day := at[:10]
		add(key{day, target, name, "alerts"}, float64(count))
		if prio >= 5 {
			add(key{day, target, name, "alerts_critical"}, float64(count))
		}
		if len(events) < homelabMaxEv {
			word := priorityWord[prio]
			if word == "" {
				word = "default"
			}
			ev := homelabEvent{At: at, Target: target, Name: name, Kind: "alert", Value: float64(count), Detail: word}
			if s.cfg.BaseURL != "" {
				ev.URL = strings.TrimRight(s.cfg.BaseURL, "/") + "/alerts/" + strconv.FormatInt(id, 10)
			}
			events = append(events, ev)
		} else {
			complete = false
		}
	}
	if err := rows.Err(); err != nil {
		s.fail(w, err, "homelab")
		return
	}
	days := make([]homelabDay, 0, len(order))
	for _, k := range order {
		days = append(days, homelabDay{Day: k.day, Target: k.target, Name: k.name, Metric: k.metric, Value: sums[k]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema_version": homelabSchema, "app": "alerts", "complete": complete,
		"since": sinceStamp, "until": now.Format("2006-01-02"), "generated_at": now.Format(time.RFC3339),
		"metrics": map[string]string{"alerts": "Alerts in admins' inboxes", "alerts_critical": "Urgent alerts"},
		"days":    days, "events": events,
	})
}
