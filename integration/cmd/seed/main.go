// Command seed fills an empty Chef Infra Server, Cinc Server or
// cinc-server-ng with the cases a backup and restore must carry over, for the
// end-to-end jobs in .github/workflows/ci.yml. It signs as a superuser and
// uses only the public API, so it runs against either server.
//
// It creates two organizations, acme and globex, and in them:
//   - users alice, carol and bob; carol has a second key, and alice belongs
//     to both orgs
//   - clients, one with a second key and one sharing the user alice's name
//   - nested groups (ops inside devs) holding users and clients
//   - nodes (one with an integer beyond float64's precision), roles,
//     environments with cookbook constraints, and a data bag with items
//   - two versions of a cookbook that share a file, the same file again in
//     globex, and a frozen cookbook version
//   - a policy pushed to a policy group with its cookbook artifact, plus a
//     revision no group points at
//   - a node ACL that grants the user alice and the client alice different
//     permissions
//
// Then bob, after being put in a group and a node ACL, is removed from acme
// and deleted. The Erlang Cinc Server keeps his name in that group and ACL
// (cinc-server-ng removes it), so a backup of an Erlang server names a user it
// doesn't hold, and restore must drop exactly that name. The deleted user is
// printed on stdout as "deleted-user bob", for the job to check restore's
// report against.
//
// Usage: seed --server URL --key pivotal.pem [--user pivotal]
package main

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	cinc "github.com/cinc-project/cinc-api"
)

func main() {
	server := flag.String("server", "", "server URL, e.g. https://chef.example.com")
	keyPath := flag.String("key", "", "the superuser's private key")
	user := flag.String("user", "pivotal", "the superuser to sign as")
	flag.Parse()
	if *server == "" || *keyPath == "" {
		fmt.Fprintln(os.Stderr, "usage: seed --server URL --key pivotal.pem [--user pivotal]")
		os.Exit(2)
	}
	if err := run(context.Background(), *server, *keyPath, *user); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

type seeder struct {
	ctx  context.Context
	url  string
	user string
	key  *rsa.PrivateKey
	hc   *http.Client
	root *cinc.Client
	err  error
}

func run(ctx context.Context, server, keyPath, user string) error {
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		return err
	}
	key, err := cinc.ParseKey(pem)
	if err != nil {
		return err
	}
	s := &seeder{ctx: ctx, url: server, user: user, key: key, hc: &http.Client{Timeout: 60 * time.Second}}
	s.root = s.client("_") // Config needs an org; Do ignores it.
	if s.err != nil {
		return s.err
	}
	s.seed()
	return s.err
}

// client returns a client for org, signing as the superuser.
func (s *seeder) client(org string) *cinc.Client {
	c, err := cinc.NewClient(cinc.Config{ServerURL: s.url, Org: org, ClientName: s.user, Key: s.key},
		cinc.WithHTTPClient(s.hc), cinc.WithUserAgent("cinc-server-backup-seed"))
	if err != nil && s.err == nil {
		s.err = err
	}
	return c
}

// do sends one request and returns the response body. After the first
// failure it does nothing, so seed reads as a list of steps.
func (s *seeder) do(method, path, body string) []byte {
	if s.err != nil {
		return nil
	}
	var b []byte
	if body != "" {
		b = []byte(body)
	}
	out, _, err := s.root.Do(s.ctx, method, path, b)
	if err != nil {
		s.err = fmt.Errorf("%s %s: %w", method, path, err)
	}
	return out
}

func (s *seeder) check(what string, err error) {
	if err != nil && s.err == nil {
		s.err = fmt.Errorf("%s: %w", what, err)
	}
}

func (s *seeder) seed() {
	// Users.
	for _, u := range []string{"alice", "bob", "carol"} {
		s.do("POST", "/users", fmt.Sprintf(
			`{"username":%q,"email":"%s@example.com","first_name":%q,"last_name":"Example","display_name":%q,"password":"correct-horse-battery-%s","create_key":true}`,
			u, u, u, u, u))
	}
	s.addKey("/users/carol/keys", "/users/alice/keys/default", "laptop")

	// Orgs and members.
	s.do("POST", "/organizations", `{"name":"acme","full_name":"Acme Corporation"}`)
	s.do("POST", "/organizations", `{"name":"globex","full_name":"Globex"}`)
	for _, m := range [][2]string{{"acme", "alice"}, {"acme", "bob"}, {"acme", "carol"}, {"globex", "alice"}} {
		s.do("POST", "/organizations/"+m[0]+"/users", fmt.Sprintf(`{"username":%q}`, m[1]))
	}

	s.acme()
	s.globex()
	s.policies()
	s.deleteBob()
}

func (s *seeder) acme() {
	const o = "/organizations/acme"
	for _, c := range []string{"web01", "db01", "alice"} {
		s.do("POST", o+"/clients", fmt.Sprintf(`{"name":%q,"create_key":true}`, c))
	}
	s.addKey(o+"/clients/db01/keys", o+"/clients/web01/keys/default", "rotated")

	s.do("POST", o+"/groups", `{"groupname":"ops"}`)
	s.do("POST", o+"/groups", `{"groupname":"devs"}`)
	s.do("PUT", o+"/groups/ops", `{"groupname":"ops","actors":{"users":["carol"],"clients":["web01"],"groups":[]}}`)
	s.do("PUT", o+"/groups/devs", `{"groupname":"devs","actors":{"users":["alice","bob"],"clients":["db01"],"groups":["ops"]}}`)

	s.do("POST", o+"/environments", `{"name":"prod","description":"Production","json_class":"Chef::Environment","chef_type":"environment","cookbook_versions":{"nginx":"= 1.0.0","app":">= 2.0.0"},"default_attributes":{"tier":"prod"},"override_attributes":{}}`)
	s.do("POST", o+"/environments", `{"name":"staging","json_class":"Chef::Environment","chef_type":"environment","cookbook_versions":{},"default_attributes":{},"override_attributes":{"debug":true}}`)
	s.do("POST", o+"/roles", `{"name":"web","description":"Web tier","json_class":"Chef::Role","chef_type":"role","run_list":["recipe[nginx]"],"env_run_lists":{"prod":["recipe[nginx]","recipe[app]"]},"default_attributes":{"nginx":{"workers":4}},"override_attributes":{}}`)
	s.do("POST", o+"/roles", `{"name":"db","json_class":"Chef::Role","chef_type":"role","run_list":[],"default_attributes":{},"override_attributes":{}}`)
	s.do("POST", o+"/nodes", `{"name":"web01","json_class":"Chef::Node","chef_type":"node","chef_environment":"prod","run_list":["role[web]"],"normal":{"big":9007199254740993,"ratio":1000.0,"tags":["frontend"]},"automatic":{"platform":"ubuntu"},"default":{},"override":{}}`)
	s.do("POST", o+"/nodes", `{"name":"db01","json_class":"Chef::Node","chef_type":"node","chef_environment":"_default","run_list":["role[db]"],"normal":{},"automatic":{},"default":{},"override":{}}`)
	s.do("POST", o+"/data", `{"name":"secrets"}`)
	s.do("POST", o+"/data/secrets", `{"id":"db","password":"hunter2","port":5432}`)
	s.do("POST", o+"/data/secrets", `{"id":"api","token":"abc123"}`)

	// The user alice may update web01 and the client alice may delete it;
	// bob may read it.
	s.do("PUT", o+"/nodes/web01/_acl/update", `{"update":{"actors":[],"users":["alice"],"clients":[],"groups":["admins","devs"]}}`)
	s.do("PUT", o+"/nodes/web01/_acl/delete", `{"delete":{"actors":[],"users":[],"clients":["alice"],"groups":["admins"]}}`)
	s.do("PUT", o+"/nodes/web01/_acl/read", `{"read":{"actors":[],"users":["alice","bob"],"clients":["web01"],"groups":["admins","users","clients"]}}`)

	c := s.client("acme")
	if s.err != nil {
		return
	}
	// nginx 1.0.0 and 1.1.0 share recipes/default.rb, so the backup stores
	// it once; app 2.0.0 is frozen.
	for _, v := range []string{"1.0.0", "1.1.0"} {
		s.upload(c, "nginx", v, map[string]string{"recipes/default.rb": "package 'nginx'\n", "attributes/default.rb": "default['nginx']['v'] = '" + v + "'\n"})
	}
	s.upload(c, "app", "2.0.0", map[string]string{"recipes/default.rb": "log 'app'\n", "templates/default/app.conf.erb": "port <%= @port %>\n"}, cinc.WithFreeze())
}

func (s *seeder) globex() {
	const o = "/organizations/globex"
	s.do("POST", o+"/clients", `{"name":"build01","create_key":true}`)
	s.do("POST", o+"/roles", `{"name":"base","json_class":"Chef::Role","chef_type":"role","run_list":["recipe[nginx]"],"default_attributes":{},"override_attributes":{}}`)
	s.do("POST", o+"/nodes", `{"name":"build01","json_class":"Chef::Node","chef_type":"node","chef_environment":"_default","run_list":["role[base]"],"normal":{},"automatic":{},"default":{},"override":{}}`)
	c := s.client("globex")
	if s.err != nil {
		return
	}
	// The same file as acme's nginx: one blob in the backup, uploaded into
	// each org on restore.
	s.upload(c, "nginx", "1.0.0", map[string]string{"recipes/default.rb": "package 'nginx'\n", "attributes/default.rb": "default['nginx']['v'] = '1.0.0'\n"})
}

// policies pushes policy web to group prod with its cookbook artifact, and
// adds a revision no group points at.
func (s *seeder) policies() {
	if s.err != nil {
		return
	}
	c := s.client("acme")
	cb := s.local("site", "0.1.0", map[string]string{"recipes/default.rb": "log 'site'\n"})
	if s.err != nil {
		return
	}
	ident, dotted := cb.Identifiers()
	lock := func(rev string) []byte {
		return []byte(`{"revision_id":"` + rev + `","name":"web","run_list":["recipe[site::default]"],"named_run_lists":{},` +
			`"cookbook_locks":{"site":{"version":"0.1.0","identifier":"` + ident + `","dotted_decimal_identifier":"` + dotted + `","cache_key":null,"source_options":{"path":"."}}},` +
			`"default_attributes":{},"override_attributes":{},"solution_dependencies":{"Policyfile":[],"dependencies":{}}}`)
	}
	_, _, err := c.Policies.PushRevision(s.ctx, lock(strings.Repeat("a", 40)), "prod", map[string]*cinc.LocalCookbook{"site": cb})
	s.check("push policy web to prod", err)
	s.do("POST", "/organizations/acme/policies/web/revisions", string(lock(strings.Repeat("b", 40))))
}

// deleteBob removes bob from acme and deletes him, leaving his name in the
// devs group and web01's read ACL on the Erlang Cinc Server.
func (s *seeder) deleteBob() {
	s.do("DELETE", "/organizations/acme/users/bob", "")
	s.do("DELETE", "/users/bob", "")
	if s.err == nil {
		fmt.Println("deleted-user bob")
	}
}

// addKey adds a second key named name at keysPath, reusing the public key
// at from.
func (s *seeder) addKey(keysPath, from, name string) {
	body := s.do("GET", from, "")
	if s.err != nil {
		return
	}
	var k struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(body, &k); err != nil || k.PublicKey == "" {
		s.check("read "+from, fmt.Errorf("no public_key in %s", body))
		return
	}
	b, _ := json.Marshal(map[string]string{"name": name, "public_key": k.PublicKey, "expiration_date": "2099-12-31T00:00:00Z"})
	s.do("POST", keysPath, string(b))
}

// local writes a cookbook to a temp dir and loads it.
func (s *seeder) local(name, version string, files map[string]string) *cinc.LocalCookbook {
	if s.err != nil {
		return nil
	}
	dir, err := os.MkdirTemp("", "seed-"+name)
	if err != nil {
		s.check("temp dir", err)
		return nil
	}
	files["metadata.json"] = fmt.Sprintf(`{"name":%q,"version":%q}`, name, version)
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			s.check(p, err)
			return nil
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			s.check(p, err)
			return nil
		}
	}
	cb, err := cinc.LocalCookbookFromDir(dir, version)
	s.check("load cookbook "+name, err)
	return cb
}

func (s *seeder) upload(c *cinc.Client, name, version string, files map[string]string, opts ...cinc.CookbookUploadOption) {
	cb := s.local(name, version, files)
	if s.err != nil {
		return
	}
	s.check("upload "+name+" "+version, c.Cookbooks.Upload(s.ctx, cb, opts...))
}
