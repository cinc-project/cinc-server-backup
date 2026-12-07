// Package restore writes a backup into a Chef Infra Server compatible server
// through its API.
package restore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"

	cinc "github.com/cinc-project/cinc-api"

	"github.com/cinc-project/cinc-server-backup/compare"
	"github.com/cinc-project/cinc-server-backup/format"
	"github.com/cinc-project/cinc-server-backup/internal/refs"
)

// Options tune a restore.
type Options struct {
	// Concurrency bounds the requests in flight. Zero means 8.
	Concurrency int
	// Dangling says what to do with ACL entries and group members naming
	// what the backup does not hold. Empty means DanglingDrop.
	Dangling Dangling
	// Orgs restores only these organizations (all when empty), and
	// ExcludeOrgs leaves these out. The users the restored orgs name come
	// along: members, invitees, group members and ACL entries.
	Orgs, ExcludeOrgs []string
	// Merge says what to do with what the target already holds. Empty
	// (MergeNone) refuses a target holding any org or user being restored.
	Merge Merge
	// DryRun plans the restore without changing the target: it reads what it
	// needs to decide, records each write instead of sending it, and reports
	// what it would do. Reasons the restore would refuse to start go to
	// Report.Conflicts rather than failing, and the plan carries on as if
	// they had been allowed (--merge skip, --dangling drop).
	DryRun bool
	// ForceFrozen lets MergeOverwrite replace a frozen cookbook version.
	ForceFrozen bool
	// Prune, with MergeOverwrite, also deletes what the restored orgs on the
	// target hold that the backup doesn't, and on a full restore into a
	// target with no other orgs, the users it doesn't hold.
	Prune bool
}

// Report says what a restore did.
type Report struct {
	mu sync.Mutex
	// Restored counts what was written, by kind.
	Restored map[string]int
	// Skipped counts what the target already held and was left as it was
	// (MergeSkip, or MergeOverwrite where it already matched), by kind.
	Skipped map[string]int
	// Updated counts what the target held differently and was made to match
	// the backup (MergeOverwrite), by kind.
	Updated map[string]int
	// Pruned counts what was deleted because the backup doesn't hold it
	// (Prune), by kind.
	Pruned map[string]int
	// PrunedUsers says whether users were pruned too (see Options.Prune).
	PrunedUsers bool
	// Warnings lists what was left out, and why.
	Warnings []format.Warning
	// Writes lists the requests a dry run would send, sorted by path.
	Writes []Write
	// Conflicts lists why a dry-run restore would refuse to start. Empty
	// means it would run.
	Conflicts []string
}

func (r *Report) add(kind string) { r.mu.Lock(); r.Restored[kind]++; r.mu.Unlock() }
func (r *Report) warn(w format.Warning) {
	r.mu.Lock()
	r.Warnings = append(r.Warnings, w)
	r.mu.Unlock()
}

var usag = refs.USAG

// ToAPI restores everything in r into the server c talks to. c must sign as
// a superuser; that superuser itself is left as the target has it. The
// target must not already hold any of the organizations or users it restores.
//
// Objects are written in dependency order: users and their keys, orgs and
// membership, then per org containers, clients and keys, groups, objects,
// cookbooks and artifacts (files uploaded from the backup), policies, and
// ACLs last, once everything they name exists.
func ToAPI(ctx context.Context, r *format.Reader, c *cinc.Client, opts Options) (*Report, error) {
	n := opts.Concurrency
	if n <= 0 {
		n = 8
	}
	mode := opts.Dangling
	if mode == "" {
		mode = DanglingDrop
	}
	rs := &restorer{
		r: r, c: c, n: n, super: c.ClientName(), merge: opts.Merge, track: newTracker(), dry: opts.DryRun,
		forceFrozen: opts.ForceFrozen, pruning: opts.Prune,
		rep: &Report{Restored: map[string]int{}, Skipped: map[string]int{}, Updated: map[string]int{}, Pruned: map[string]int{}},
	}
	if opts.Prune && opts.Merge != MergeOverwrite {
		return nil, errors.New("pruning needs MergeOverwrite: it deletes what the backup doesn't hold, so the rest must match it too")
	}
	sel, err := refs.Select(r, opts.Orgs, opts.ExcludeOrgs)
	if err != nil {
		return nil, err
	}
	rs.sel = sel
	rs.refs = refs.FromBackup(r, rs.super)
	orgs := rs.orgs()
	users := rs.users()
	if err := rs.preflight(ctx, orgs, users); err != nil {
		return nil, err
	}
	if rs.dry && mode == DanglingFail {
		// Plan as drop, and say the real run would stop on them.
		mode = DanglingDrop
		defer func() {
			if n := countDangling(rs.rep.Warnings); n > 0 {
				rs.rep.conflict(fmt.Sprintf("the backup names %d users, clients or groups it doesn't hold (--dangling fail)", n))
			}
		}()
	}
	warns, err := rs.resolve(ctx, mode)
	if err != nil {
		return nil, err
	}
	rs.rep.Warnings = warns
	if err := rs.each(ctx, users, rs.user); err != nil {
		return rs.rep, err
	}
	if err := rs.each(ctx, orgs, rs.org); err != nil {
		return rs.rep, err
	}
	if err := rs.each(ctx, orgs, rs.orgContents); err != nil {
		return rs.rep, err
	}
	// User ACLs last: they may name other users.
	if err := rs.each(ctx, users, rs.userACL); err != nil {
		return rs.rep, err
	}
	if rs.rep.PrunedUsers, err = rs.pruneUsers(ctx); err != nil {
		return rs.rep, err
	}
	sort.Slice(rs.rep.Warnings, func(i, j int) bool { return rs.rep.Warnings[i].Path < rs.rep.Warnings[j].Path })
	rs.rep.sortWrites()
	return rs.rep, nil
}

type restorer struct {
	r     *format.Reader
	c     *cinc.Client
	n     int
	super string
	rep   *Report
	refs  *refs.Known
	sel   *refs.Selection
	merge Merge
	track *tracker
	// onTarget lists the orgs and users the target held before this run.
	onTarget map[string]bool
	dry      bool
	// forceFrozen lets an overwrite replace a frozen cookbook version.
	forceFrozen bool
	pruning     bool
	// planned counts, per org, the cookbook files a dry run would upload.
	planned sync.Map
}

// each runs fn for every item, at most n at a time, and returns the first
// error; the others are cancelled.
func (rs *restorer) each(ctx context.Context, items []string, fn func(context.Context, string) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	sem := make(chan struct{}, rs.n)
	var wg sync.WaitGroup
	for _, it := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(ctx, it); err != nil {
				cancel(err)
			}
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

// do sends body to path at API version v and returns the response body.
func (rs *restorer) do(ctx context.Context, method, p string, body []byte, v string) ([]byte, error) {
	if v == "" {
		v = "1"
	}
	if rs.dry && method != "GET" {
		rs.rep.record(method, p)
		return nil, nil
	}
	// cinc-api's errors already name the method and path.
	data, _, err := rs.c.Do(cinc.ContextWithServerAPIVersion(ctx, v), method, p, body)
	return data, err
}

// object reads and decodes a backup object, keeping numbers exact.
func (rs *restorer) object(p string) (map[string]any, error) {
	data, err := rs.r.Object(p)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return m, nil
}

func esc(s string) string { return url.PathEscape(s) }

// names returns the last path element, without .json, of each backup path
// under dir that sits directly in it.
func (rs *restorer) names(dir string) []string {
	var out []string
	for _, p := range rs.r.Paths(dir) {
		rest := strings.TrimPrefix(p, dir)
		if !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".json") {
			out = append(out, strings.TrimSuffix(rest, ".json"))
		}
	}
	return out
}

func (rs *restorer) orgs() []string { return rs.sel.Orgs }

// users lists the selected users but the target's own superuser.
func (rs *restorer) users() []string {
	var out []string
	for _, u := range rs.sel.Users {
		if u != rs.super {
			out = append(out, u)
		}
	}
	return out
}

// preflight records which of the orgs and users being restored the target
// already has. Without MergeSkip it refuses a target that has any.
func (rs *restorer) preflight(ctx context.Context, orgs, users []string) error {
	var clash []string
	rs.onTarget = map[string]bool{}
	check := func(p, what string) error {
		_, _, err := rs.c.Do(cinc.ContextWithServerAPIVersion(ctx, "1"), "GET", p, nil)
		switch {
		case err == nil:
			rs.onTarget[what] = true
			clash = append(clash, what)
		case !errors.Is(err, cinc.ErrNotFound):
			return fmt.Errorf("GET %s: %w", p, err)
		}
		return nil
	}
	for _, o := range orgs {
		if err := check("/organizations/"+esc(o), "organization "+o); err != nil {
			return err
		}
	}
	for _, u := range users {
		if err := check("/users/"+esc(u), "user "+u); err != nil {
			return err
		}
	}
	if len(clash) > 0 && !rs.merging() && rs.dry {
		for _, c := range clash {
			rs.rep.conflict("the target already has " + c + " (--merge skip would keep it)")
		}
		rs.merge = MergeSkip // plan the rest as --merge skip would run it
		return nil
	}
	if len(clash) > 0 && !rs.merging() {
		return fmt.Errorf("the target already has %s; restore needs a server without them, or --merge skip to keep what it has and add the rest", strings.Join(clash, ", "))
	}
	return nil
}

func randomPassword() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// defaultKey returns the public key of the actor's "default" key in the
// backup, if it has one.
func (rs *restorer) defaultKey(dir string) (string, error) {
	if _, ok := rs.r.Entry(dir + "/keys/default.json"); !ok {
		return "", nil
	}
	k, err := rs.object(dir + "/keys/default.json")
	if err != nil {
		return "", err
	}
	s, _ := k["public_key"].(string)
	return s, nil
}

// extraKeys adds every key but "default" of the actor at dir to base.
func (rs *restorer) extraKeys(ctx context.Context, dir, base, kind string) error {
	for _, name := range rs.names(dir + "/keys/") {
		if name == "default" {
			continue
		}
		k, err := rs.object(dir + "/keys/" + name + ".json")
		if err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{"name": k["name"], "public_key": k["public_key"], "expiration_date": k["expiration_date"]})
		if _, err := rs.do(ctx, "POST", base+"/keys", body, "1"); err != nil {
			return err
		}
		rs.rep.add(kind + "_keys")
	}
	return nil
}

func (rs *restorer) user(ctx context.Context, u string) error {
	dir := "server/users/" + u
	if rs.onTarget["user "+u] {
		// Its keys and password stay the target's either way.
		same, err := rs.sameActor(ctx, "/users/"+esc(u), dir)
		if err != nil {
			return err
		}
		if same {
			if same, err = rs.sameLogin(ctx, u, dir); err != nil {
				return err
			}
		}
		if !same {
			rs.track.stranger("users/" + u)
			rs.rep.warn(format.Warning{Code: "merge.different_user", Path: dir + ".json",
				Detail: "the target's user " + u + " has a different key, so it gets none of the backup's memberships or permissions"})
			rs.rep.skip("users")
			return nil
		}
		if !rs.overwriting() {
			rs.rep.skip("users")
			return nil
		}
		doc, err := rs.object(dir + ".json")
		if err != nil {
			return err
		}
		for _, k := range []string{"public_key", "chef_key", "create_key", "uri", "private_key", "password"} {
			delete(doc, k)
		}
		body, _ := json.Marshal(doc)
		return rs.replace(ctx, "users", replacement{url: "/users/" + esc(u), path: dir + ".json", body: body})
	}
	doc, err := rs.object(dir + ".json")
	if err != nil {
		return err
	}
	for _, k := range []string{"public_key", "chef_key", "create_key", "uri", "private_key"} {
		delete(doc, k)
	}
	pub, err := rs.defaultKey(dir)
	if err != nil {
		return err
	}
	if pub != "" {
		doc["public_key"] = pub
	}
	// The API stores only a hash of a plaintext password, so the real hash
	// cannot be restored here; a random one keeps the account locked until
	// the host tier or a reset sets it.
	doc["password"] = randomPassword()
	body, _ := json.Marshal(doc)
	if _, err := rs.do(ctx, "POST", "/users", body, "1"); err != nil {
		return err
	}
	rs.track.madeUser(u)
	rs.rep.add("users")
	return rs.extraKeys(ctx, dir, "/users/"+esc(u), "user")
}

func (rs *restorer) org(ctx context.Context, o string) error {
	doc, err := rs.object("orgs/" + o + "/org.json")
	if err != nil {
		return err
	}
	if rs.onTarget["organization "+o] && rs.overwriting() {
		body, _ := json.Marshal(map[string]any{"name": o, "full_name": doc["full_name"]})
		if err := rs.replace(ctx, "orgs", replacement{url: "/organizations/" + esc(o), path: "orgs/" + o + "/org.json", body: body}); err != nil {
			return err
		}
	} else if rs.onTarget["organization "+o] {
		rs.rep.skip("orgs")
	} else {
		body, _ := json.Marshal(map[string]any{"name": o, "full_name": doc["full_name"]})
		if _, err := rs.do(ctx, "POST", "/organizations", body, "1"); err != nil {
			return err
		}
		rs.track.madeOrg(o)
		rs.rep.add("orgs")
	}
	base := "/organizations/" + esc(o)
	if data, err := rs.r.Object("orgs/" + o + "/members.json"); err == nil {
		var members []struct {
			User struct {
				Username string `json:"username"`
			} `json:"user"`
		}
		if err := json.Unmarshal(data, &members); err != nil {
			return fmt.Errorf("orgs/%s/members.json: %w", o, err)
		}
		for _, m := range members {
			if rs.track.isStranger("users/" + m.User.Username) {
				continue
			}
			b, _ := json.Marshal(map[string]string{"username": m.User.Username})
			if ok, err := rs.write(ctx, "members", "POST", base+"/users", b, rs.at(o, base+"/users/"+esc(m.User.Username)), nil); err != nil {
				return err
			} else if ok {
				rs.rep.add("members")
				rs.joins(o, "users", m.User.Username) // and a new member to the users group
			}
		}
	}
	if data, err := rs.r.Object("orgs/" + o + "/invitations.json"); err == nil {
		var invites []struct {
			Username string `json:"username"`
		}
		if err := json.Unmarshal(data, &invites); err != nil {
			return fmt.Errorf("orgs/%s/invitations.json: %w", o, err)
		}
		for _, inv := range invites {
			if rs.track.isStranger("users/" + inv.Username) {
				continue
			}
			b, _ := json.Marshal(map[string]string{"user": inv.Username})
			if ok, err := rs.write(ctx, "invitations", "POST", base+"/association_requests", b, func(ctx context.Context) (bool, error) { return rs.invited(ctx, o, inv.Username) }, nil); err != nil {
				return err
			} else if ok {
				rs.rep.add("invitations")
			}
		}
	}
	return nil
}

// existing lists the names in a target collection.
func (rs *restorer) existing(ctx context.Context, o, coll, p string) (map[string]bool, error) {
	if rs.dry && rs.track.newOrg(o) {
		return orgDefaults(o, coll), nil // the org doesn't exist yet to ask
	}
	data, err := rs.do(ctx, "GET", p, nil, "1")
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", p, err)
	}
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out, nil
}

func (rs *restorer) orgContents(ctx context.Context, o string) error {
	for _, step := range []func(context.Context, string) error{
		rs.containers, rs.clients, rs.groups, rs.plainObjects, rs.dataBags,
		rs.cookbooks, rs.artifacts, rs.policies, rs.acls, rs.prune,
	} {
		if err := step(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

func (rs *restorer) containers(ctx context.Context, o string) error {
	base := "/organizations/" + esc(o) + "/containers"
	have, err := rs.existing(ctx, o, "containers", base)
	if err != nil {
		return err
	}
	var missing []string
	for _, n := range rs.names("orgs/" + o + "/containers/") {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	return rs.each(ctx, missing, func(ctx context.Context, n string) error {
		b, _ := json.Marshal(map[string]string{"containername": n, "containerpath": n})
		if _, err := rs.do(ctx, "POST", base, b, "1"); err != nil {
			return err
		}
		rs.track.madeObject(o, "containers", n)
		rs.rep.add("containers")
		return nil
	})
}

func (rs *restorer) clients(ctx context.Context, o string) error {
	base := "/organizations/" + esc(o) + "/clients"
	have, err := rs.existing(ctx, o, "clients", base)
	if err != nil {
		return err
	}
	return rs.each(ctx, rs.names("orgs/"+o+"/clients/"), func(ctx context.Context, name string) error {
		dir := "orgs/" + o + "/clients/" + name
		doc, err := rs.object(dir + ".json")
		if err != nil {
			return err
		}
		pub, err := rs.defaultKey(dir)
		if err != nil {
			return err
		}
		cbase := base + "/" + esc(name)
		if have[name] && !rs.track.newOrg(o) {
			// Its keys stay the target's either way.
			same, err := rs.sameActor(ctx, cbase, dir)
			if err != nil {
				return err
			}
			if !same {
				rs.track.stranger(o + "/clients/" + name)
				rs.rep.warn(format.Warning{Code: "merge.different_client", Path: dir + ".json",
					Detail: "the target's client " + name + " has a different key, so it gets none of the backup's memberships or permissions"})
			}
			if !same || !rs.overwriting() {
				rs.rep.skip("clients")
				return nil
			}
			body := map[string]any{"name": name}
			if v, ok := doc["validator"]; ok {
				body["validator"] = v
			}
			b, _ := json.Marshal(body)
			return rs.replace(ctx, "clients", replacement{url: cbase, path: dir + ".json", body: b})
		}
		if have[name] {
			// Created with the org (the validator): put back its key, so
			// existing validation.pem files keep working.
			if pub != "" {
				b, _ := json.Marshal(map[string]string{"name": "default", "public_key": pub, "expiration_date": "infinity"})
				if _, err := rs.do(ctx, "PUT", cbase+"/keys/default", b, "1"); err != nil {
					return err
				}
			}
		} else {
			body := map[string]any{"name": name}
			if v, ok := doc["validator"]; ok {
				body["validator"] = v
			}
			if pub != "" {
				body["public_key"] = pub
			}
			b, _ := json.Marshal(body)
			if _, err := rs.do(ctx, "POST", base, b, "1"); err != nil {
				return err
			}
			rs.track.madeObject(o, "clients", name)
			rs.joins(o, "clients", name) // the server adds a new client to the clients group
		}
		rs.rep.add("clients")
		return rs.extraKeys(ctx, dir, cbase, "client")
	})
}

func stringsOf(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, e := range l {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (rs *restorer) groups(ctx context.Context, o string) error {
	base := "/organizations/" + esc(o) + "/groups"
	have, err := rs.existing(ctx, o, "groups", base)
	if err != nil {
		return err
	}
	var all []string
	for _, g := range rs.names("orgs/" + o + "/groups/") {
		if !usag.MatchString(g) {
			all = append(all, g)
		}
	}
	// Create every group first, so membership can name any of them.
	var missing []string
	for _, g := range all {
		if !have[g] {
			missing = append(missing, g)
		}
	}
	if err := rs.each(ctx, missing, func(ctx context.Context, g string) error {
		b, _ := json.Marshal(map[string]string{"groupname": g})
		if _, err := rs.do(ctx, "POST", base, b, "1"); err != nil {
			return err
		}
		rs.track.madeObject(o, "groups", g)
		return nil
	}); err != nil {
		return err
	}
	return rs.each(ctx, all, func(ctx context.Context, g string) error {
		doc, err := rs.object("orgs/" + o + "/groups/" + g + ".json")
		if err != nil {
			return err
		}
		// Keep the per-user groups the target made when members joined; the
		// backup's are named after ids the target does not have.
		var target map[string]any
		if !rs.dry || !rs.track.created(o, "groups", g) {
			cur, err := rs.do(ctx, "GET", base+"/"+esc(g), nil, "1")
			if err != nil {
				return err
			}
			_ = json.Unmarshal(cur, &target)
		}
		// Dangling names were reported by resolve.
		users, clients, groups, _ := rs.refs.Members(o, doc)
		users = rs.withoutStrangers(o, "users", users)
		clients = rs.withoutStrangers(o, "clients", clients)
		if !rs.track.created(o, "groups", g) && rs.overwriting() {
			// Exactly the backup's members, with the target's own per-user
			// groups kept, written only if that differs from what it has.
			for _, sub := range stringsOf(target["groups"]) {
				if usag.MatchString(sub) {
					groups = append(groups, sub)
				}
			}
			haveUsers := append(stringsOf(target["users"]), rs.joined(o, g, "users")...)
			haveClients := append(stringsOf(target["clients"]), rs.joined(o, g, "clients")...)
			if sameSet(haveUsers, users) && sameSet(haveClients, clients) && sameSet(stringsOf(target["groups"]), groups) {
				rs.rep.skip("groups")
				return nil
			}
			b, _ := json.Marshal(map[string]any{"groupname": g, "actors": map[string]any{"users": users, "clients": clients, "groups": groups}})
			if _, err := rs.do(ctx, "PUT", base+"/"+esc(g), b, "1"); err != nil {
				return err
			}
			rs.rep.update("groups")
			return nil
		}
		if !rs.track.created(o, "groups", g) {
			// The target's group: add the backup's members it lacks.
			var cu, cc, cg bool
			users, cu = union(append(stringsOf(target["users"]), rs.joined(o, g, "users")...), users)
			clients, cc = union(append(stringsOf(target["clients"]), rs.joined(o, g, "clients")...), clients)
			groups, cg = union(stringsOf(target["groups"]), groups)
			if !cu && !cc && !cg {
				rs.rep.skip("groups")
				return nil
			}
		} else {
			for _, sub := range stringsOf(target["groups"]) {
				if usag.MatchString(sub) {
					groups = append(groups, sub)
				}
			}
		}
		b, _ := json.Marshal(map[string]any{"groupname": g, "actors": map[string]any{"users": users, "clients": clients, "groups": groups}})
		if _, err := rs.do(ctx, "PUT", base+"/"+esc(g), b, "1"); err != nil {
			return err
		}
		rs.rep.add("groups")
		return nil
	})
}

// plainObjects posts environments, roles and nodes exactly as backed up.
func (rs *restorer) plainObjects(ctx context.Context, o string) error {
	for _, coll := range []string{"environments", "roles", "nodes"} {
		base := "/organizations/" + esc(o) + "/" + coll
		var items []string
		for _, n := range rs.names("orgs/" + o + "/" + coll + "/") {
			if coll == "environments" && n == "_default" {
				continue // every org has it, and it cannot be changed
			}
			items = append(items, n)
		}
		if err := rs.each(ctx, items, func(ctx context.Context, n string) error {
			p := "orgs/" + o + "/" + coll + "/" + n + ".json"
			data, err := rs.r.Object(p)
			if err != nil {
				return err
			}
			if ok, err := rs.write(ctx, coll, "POST", base, data, rs.at(o, base+"/"+esc(n)),
				&replacement{url: base + "/" + esc(n), path: p, body: data}); err != nil || !ok {
				return err
			}
			rs.track.madeObject(o, coll, n)
			rs.rep.add(coll)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (rs *restorer) dataBags(ctx context.Context, o string) error {
	base := "/organizations/" + esc(o) + "/data"
	return rs.each(ctx, rs.names("orgs/"+o+"/data_bags/"), func(ctx context.Context, bag string) error {
		b, _ := json.Marshal(map[string]string{"name": bag})
		if ok, err := rs.write(ctx, "data_bags", "POST", base, b, rs.at(o, base+"/"+esc(bag)), nil); err != nil {
			return err
		} else if ok {
			rs.track.madeObject(o, "data", bag)
			rs.rep.add("data_bags")
		}
		for _, item := range rs.names("orgs/" + o + "/data_bags/" + bag + "/") {
			ip := "orgs/" + o + "/data_bags/" + bag + "/" + item + ".json"
			data, err := rs.r.Object(ip)
			if err != nil {
				return err
			}
			if ok, err := rs.write(ctx, "data_bag_items", "POST", base+"/"+esc(bag), data, rs.at(o, base+"/"+esc(bag)+"/"+esc(item)),
				&replacement{url: base + "/" + esc(bag) + "/" + esc(item), path: ip, body: data}); err != nil {
				return err
			} else if ok {
				rs.rep.add("data_bag_items")
			}
		}
		return nil
	})
}

// versions lists name/version pairs under orgs/<o>/<coll>/.
func (rs *restorer) versions(o, coll string) []string {
	prefix := "orgs/" + o + "/" + coll + "/"
	var out []string
	for _, p := range rs.r.Paths(prefix) {
		rest := strings.TrimSuffix(strings.TrimPrefix(p, prefix), ".json")
		if strings.Count(rest, "/") == 1 {
			out = append(out, rest)
		}
	}
	return out
}

func (rs *restorer) cookbooks(ctx context.Context, o string) error {
	return rs.manifests(ctx, o, "cookbooks", "cookbook_versions")
}

func (rs *restorer) artifacts(ctx context.Context, o string) error {
	return rs.manifests(ctx, o, "cookbook_artifacts", "cookbook_artifacts")
}

// manifests uploads each version's files through a sandbox, then PUTs its
// manifest as backed up, frozen state included.
func (rs *restorer) manifests(ctx context.Context, o, coll, kind string) error {
	org := "/organizations/" + esc(o)
	// A PUT would overwrite a version the target has, so look first.
	have, err := rs.targetVersions(ctx, o, coll)
	if err != nil {
		return err
	}
	return rs.each(ctx, rs.versions(o, coll), func(ctx context.Context, nv string) error {
		cb, ver := path.Split(nv)
		cb = strings.TrimSuffix(cb, "/")
		p := "orgs/" + o + "/" + coll + "/" + nv + ".json"
		e, _ := rs.r.Entry(p)
		target := org + "/" + coll + "/" + esc(cb) + "/" + esc(ver)
		exists := have[cb][ver]
		// An artifact can't change under its identifier, so it is never
		// overwritten; a cookbook version is, when it differs.
		if exists && (!rs.overwriting() || coll != "cookbooks") {
			rs.rep.skip(kind)
			return nil
		}
		if _, ok := have[cb]; !ok {
			rs.track.madeObject(o, coll, cb) // the ACL is per name
		}
		data, err := rs.r.Object(p)
		if err != nil {
			return err
		}
		if exists {
			cur, err := rs.do(ctx, "GET", target, nil, e.APIVersion)
			if err != nil {
				return err
			}
			same, err := compare.Equal(p, data, cur)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			if same {
				rs.rep.skip(kind)
				return nil
			}
			if rs.forceFrozen && frozen(cur) && !frozen(data) {
				// erchef never clears "frozen?" once set, force or not
				// (chef_wm_cookbook_version), so the content can be replaced
				// but the version stays frozen.
				rs.rep.warn(format.Warning{Code: "merge.stays_frozen", Path: p,
					Detail: "the target's " + cb + " " + ver + " is frozen; its content is replaced, but a server never unfreezes a version"})
			}
		}
		files, err := format.ManifestFiles(data)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if err := rs.upload(ctx, org, files); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		body, err := withoutFileURLs(data)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		put := target
		if exists && rs.forceFrozen {
			put += "?force=true" // replace it even if frozen
		}
		if _, err := rs.do(ctx, "PUT", put, body, e.APIVersion); err != nil {
			if exists && errors.Is(err, cinc.ErrConflict) {
				rs.rep.warn(format.Warning{Code: "merge.frozen_kept", Path: p,
					Detail: "the target's " + cb + " " + ver + " is frozen and differs; --force-frozen replaces it"})
				rs.rep.skip(kind)
				return nil
			}
			return err
		}
		if exists {
			rs.rep.update(kind)
		} else {
			rs.rep.add(kind)
		}
		return nil
	})
}

// upload puts files the org does not have yet into a sandbox and commits it.
func (rs *restorer) upload(ctx context.Context, org string, files []format.File) error {
	if len(files) == 0 {
		return nil
	}
	if rs.dry {
		// Without a sandbox there's no needs_upload to read: count each file
		// once per org. For an org the target already has, some may be there.
		for _, f := range files {
			if _, seen := rs.planned.LoadOrStore(org+"\x00"+f.Checksum, true); !seen {
				rs.rep.add("files")
			}
		}
		return nil
	}
	sums := map[string]any{}
	for _, f := range files {
		sums[f.Checksum] = nil
	}
	b, _ := json.Marshal(map[string]any{"checksums": sums})
	data, err := rs.do(ctx, "POST", org+"/sandboxes", b, "1")
	if err != nil {
		return err
	}
	var sb struct {
		ID        string `json:"sandbox_id"`
		Checksums map[string]struct {
			URL         string `json:"url"`
			NeedsUpload bool   `json:"needs_upload"`
		} `json:"checksums"`
	}
	if err := json.Unmarshal(data, &sb); err != nil {
		return fmt.Errorf("decode sandbox: %w", err)
	}
	for sum, cs := range sb.Checksums {
		if !cs.NeedsUpload {
			continue
		}
		e, ok := rs.r.Entry(format.BlobPath(sum))
		if !ok {
			return fmt.Errorf("the backup does not hold file %s", sum)
		}
		open := func() (io.ReadCloser, error) { return rs.r.Blob(sum) }
		if err := rs.c.Upload(ctx, cs.URL, sum, e.Size, open); err != nil {
			return err
		}
		rs.rep.add("files")
	}
	_, err = rs.do(ctx, "PUT", org+"/sandboxes/"+esc(sb.ID), []byte(`{"is_completed":true}`), "1")
	return err
}

// withoutFileURLs drops the server-generated url of each listed file, which a
// manifest PUT does not take.
func withoutFileURLs(manifest []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, err
	}
	changed := false
	for _, list := range []string{"all_files", "recipes", "definitions", "libraries", "attributes", "files", "templates", "resources", "providers", "root_files"} {
		raw, ok := m[list]
		if !ok {
			continue
		}
		var files []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &files); err != nil {
			return nil, err
		}
		for _, f := range files {
			delete(f, "url")
		}
		m[list], _ = json.Marshal(files)
		changed = true
	}
	if !changed {
		return manifest, nil
	}
	return json.Marshal(m)
}

func (rs *restorer) policies(ctx context.Context, o string) error {
	org := "/organizations/" + esc(o)
	revs := rs.versions(o, "policies")
	// What the target already has, so its policies' ACLs and its groups'
	// assignments are added to rather than replaced.
	// haveGroups maps each target policy group to its assignments: policy
	// name -> revision id.
	havePolicies, haveGroups := map[string]bool{}, map[string]map[string]string{}
	if !rs.track.newOrg(o) {
		pl, err := rs.listing(ctx, org+"/policies")
		if err != nil {
			return err
		}
		for n := range pl {
			havePolicies[n] = true
		}
		gl, err := rs.listing(ctx, org+"/policy_groups")
		if err != nil {
			return err
		}
		for g, raw := range gl {
			var entry struct {
				Policies map[string]struct {
					RevisionID string `json:"revision_id"`
				} `json:"policies"`
			}
			_ = json.Unmarshal(raw, &entry)
			haveGroups[g] = map[string]string{}
			for n, ref := range entry.Policies {
				haveGroups[g][n] = ref.RevisionID
			}
		}
	}
	// A revision POST creates its policy if the policy is missing, and the
	// Erlang Cinc Server fails one of two that create the same policy at
	// once with a 500 (a unique-constraint violation). So one revision of
	// each new policy goes first, and the rest once every policy exists.
	var first, rest []string
	firstOf := map[string]bool{}
	for _, pr := range revs {
		name, _, _ := strings.Cut(pr, "/")
		if havePolicies[name] || firstOf[name] {
			rest = append(rest, pr)
			continue
		}
		firstOf[name] = true
		first = append(first, pr)
	}
	restoreRev := func(ctx context.Context, pr string) error {
		data, err := rs.r.Object("orgs/" + o + "/policies/" + pr + ".json")
		if err != nil {
			return err
		}
		name, rev := path.Split(pr)
		name = strings.TrimSuffix(name, "/")
		if ok, err := rs.write(ctx, "policy_revisions", "POST", org+"/policies/"+esc(name)+"/revisions", data, rs.at(o, org+"/policies/"+esc(name)+"/revisions/"+esc(rev)), nil); err != nil || !ok {
			return err
		}
		if !havePolicies[name] {
			rs.track.madeObject(o, "policies", name)
		}
		rs.rep.add("policy_revisions")
		return nil
	}
	for _, batch := range [][]string{first, rest} {
		if err := rs.each(ctx, batch, restoreRev); err != nil {
			return err
		}
	}
	return rs.each(ctx, rs.names("orgs/"+o+"/policy_groups/"), func(ctx context.Context, g string) error {
		doc, err := rs.object("orgs/" + o + "/policy_groups/" + g + ".json")
		if err != nil {
			return err
		}
		pols, _ := doc["policies"].(map[string]any)
		_, existed := haveGroups[g]
		if !existed {
			rs.track.madeObject(o, "policy_groups", g)
		}
		wrote, changed := !existed, false
		for name, v := range pols {
			ref, _ := v.(map[string]any)
			rev, _ := ref["revision_id"].(string)
			cur, assigned := haveGroups[g][name]
			if assigned && (!rs.overwriting() || cur == rev) {
				continue // keep the target's assignment, or it's already this one
			}
			if assigned {
				changed = true
			} else {
				wrote = true
			}
			data, err := rs.r.Object("orgs/" + o + "/policies/" + name + "/" + rev + ".json")
			if err != nil {
				return fmt.Errorf("policy group %s names %s revision %s: %w", g, name, rev, err)
			}
			if _, err := rs.do(ctx, "PUT", org+"/policy_groups/"+esc(g)+"/policies/"+esc(name), data, "1"); err != nil {
				return err
			}
		}
		if existed && rs.overwriting() {
			// Exactly the backup's assignments: drop the ones it doesn't have.
			for name := range haveGroups[g] {
				if _, ok := pols[name]; ok {
					continue
				}
				if _, err := rs.do(ctx, "DELETE", org+"/policy_groups/"+esc(g)+"/policies/"+esc(name), nil, "1"); err != nil {
					return err
				}
				changed = true
			}
		}
		switch {
		case existed && (changed || wrote) && rs.overwriting():
			rs.rep.update("policy_groups")
		case wrote || changed:
			rs.rep.add("policy_groups")
		default:
			rs.rep.skip("policy_groups")
		}
		return nil
	})
}

var perms = []string{"create", "read", "update", "delete", "grant"}

// putACL writes each permission of the ACL stored at p, for an object of org
// o ("" for a user's own ACL), to base/_acl/<perm>. Per-user groups and
// dangling names are left out; resolve has already reported them. For an
// object this run created (created), the backup's ACL replaces the target's;
// for one the target already had, the backup's entries are added to it.
func (rs *restorer) putACL(ctx context.Context, p, base, o string, created bool) error {
	acl, err := rs.object(p)
	if err != nil {
		return err
	}
	var target map[string]map[string]any
	if !created {
		if target, err = rs.targetACL(ctx, base); err != nil {
			return err
		}
	}
	wrote := false
	for _, perm := range perms {
		ace, ok := acl[perm].(map[string]any)
		if !ok {
			continue
		}
		out, _, _ := rs.refs.ACE(o, ace)
		out = rs.strangersOut(o, out)
		switch {
		case !created && rs.overwriting():
			// Exactly the backup's entries, written only if they differ.
			if rs.sameACE(o, target[perm], out) {
				continue
			}
		case !created:
			var changed bool
			if out, changed = rs.mergeACE(o, target[perm], out); !changed {
				continue
			}
		}
		b, _ := json.Marshal(map[string]any{perm: out})
		if _, err := rs.do(ctx, "PUT", base+"/_acl/"+perm, b, "1"); err != nil {
			return err
		}
		wrote = true
	}
	switch {
	case created:
		rs.rep.add("acls")
	case wrote && rs.overwriting():
		rs.rep.update("acls")
	case wrote:
		rs.rep.add("acls")
	default:
		rs.rep.skip("acls")
	}
	return nil
}

func (rs *restorer) acls(ctx context.Context, o string) error {
	org := "/organizations/" + esc(o)
	prefix := "orgs/" + o + "/acls/"
	if err := rs.each(ctx, rs.aclPaths(o), func(ctx context.Context, p string) error {
		typ, file := path.Split(strings.TrimPrefix(p, prefix))
		typ = strings.TrimSuffix(typ, "/")
		name := strings.TrimSuffix(file, ".json")
		return rs.putACL(ctx, p, org+"/"+typ+"/"+esc(name), o, rs.track.created(o, typ, name))
	}); err != nil {
		return err
	}
	if _, ok := rs.r.Entry("orgs/" + o + "/acl.json"); ok {
		return rs.putACL(ctx, "orgs/"+o+"/acl.json", org+"/organizations", o, rs.track.newOrg(o))
	}
	return nil
}

func (rs *restorer) userACL(ctx context.Context, u string) error {
	p := "server/users/" + u + "/acl.json"
	if _, ok := rs.r.Entry(p); !ok {
		return nil
	}
	return rs.putACL(ctx, p, "/users/"+esc(u), "", rs.track.newUser(u))
}
