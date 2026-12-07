package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cinc-project/cinc-server-backup/restore"
)

var policyRevisionsPath = regexp.MustCompile(`^/organizations/([^/]+)/policies/([^/]+)/revisions$`)

// erchefPolicyRace fronts a server with the Erlang Cinc Server's race on a
// policy's first revision: each POST to a policy's revisions creates the
// policy if it is missing, so two arriving together for a new policy both try
// to create it, and the loser fails with a 500 (a unique-constraint
// violation in create_policy_if_needed). Here the first POST for a policy is
// held briefly, and any other POST for that policy arriving meanwhile gets
// that 500.
func erchefPolicyRace(t *testing.T, target string) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	var mu sync.Mutex
	creating, created := map[string]bool{}, map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := policyRevisionsPath.FindStringSubmatch(r.URL.Path)
		if r.Method != "POST" || m == nil {
			proxy.ServeHTTP(w, r)
			return
		}
		key := m[1] + "/" + m[2]
		mu.Lock()
		switch {
		case created[key]:
			mu.Unlock()
		case creating[key]:
			mu.Unlock()
			http.Error(w, `{"error":"internal service error"}`, http.StatusInternalServerError)
			return
		default:
			creating[key] = true
			mu.Unlock()
			time.Sleep(200 * time.Millisecond)
			defer func() {
				mu.Lock()
				created[key], creating[key] = true, false
				mu.Unlock()
			}()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A policy with several revisions restores into a server that can't create
// one policy from two requests at once: restore sends one revision of each
// new policy first, and the rest after.
func TestRestorePoliciesSurviveFirstRevisionRace(t *testing.T) {
	a := startNG(t, "acme")
	seed(t, a)
	seedPolicies(t, a) // policy web: two revisions
	r := backup(t, a)

	b := startNG(t, "unused")
	b.url = erchefPolicyRace(t, b.url)
	if _, err := restore.ToAPI(context.Background(), r, b.client(t, ""), restore.Options{Concurrency: 8}); err != nil {
		if strings.Contains(err.Error(), "500") {
			t.Fatalf("restore sent a new policy's revisions together: %v", err)
		}
		t.Fatalf("restore: %v", err)
	}
	got := backup(t, b)
	for _, rev := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		if _, ok := got.Entry("orgs/acme/policies/web/" + rev + ".json"); !ok {
			t.Errorf("revision %s of policy web missing after restore", rev)
		}
	}
}
