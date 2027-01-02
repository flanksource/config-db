package cloudflare_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/cmd/config-cloudflare/cloudflare"
	"github.com/flanksource/config-db/live/configtest"
	"github.com/flanksource/config-db/live/protocol"
)

const serveArgument = "serve-cloudflare"

func TestCloudflare(t *testing.T) {
	if os.Args[len(os.Args)-1] == serveArgument {
		if err := protocol.Serve(context.Background(), cloudflare.Scraper{}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	RegisterFailHandler(Fail)
	RunSpecs(t, "config-cloudflare")
}

const token = "the-api-token"

// answers are the results of the API at each path, of an account with one of
// everything. A path that is not here is an empty list.
func answers() map[string]string {
	return map[string]string{
		"/accounts":                           `[{"id":"acc","name":"Acme","type":"standard"}]`,
		"/zones":                              `[{"id":"z1","name":"example.com","status":"active","paused":false,"plan":{"name":"Pro"}},{"id":"z2","name":"example.org","status":"pending"}]`,
		"/zones/z1/settings/ssl":              `{"id":"ssl","value":"strict"}`,
		"/zones/z1/settings/min_tls_version":  `{"id":"min_tls_version","value":"1.2"}`,
		"/zones/z1/settings/always_use_https": `{"id":"always_use_https","value":"on"}`,
		"/zones/z1/dnssec":                    `{"status":"active"}`,
		"/zones/z1/dns_records": `[{"id":"r1","type":"CNAME","name":"app.example.com","content":"t1.cfargotunnel.com","proxied":true},
			{"id":"r2","type":"AAAA","name":"api.example.com","content":"100::","proxied":true},
			{"id":"r3","type":"A","name":"old.example.com","content":"192.0.2.1"},
			{"id":"r4","type":"TXT","name":"example.com","content":"v=spf1 -all"}]`,
		"/zones/z1/rulesets":            `[{"id":"s1","name":"zone","kind":"zone","phase":"http_request_firewall_custom"},{"id":"s2","name":"Cloudflare Managed","kind":"managed","phase":"http_request_firewall_managed"}]`,
		"/zones/z1/rulesets/s1":         `{"id":"s1","name":"zone","kind":"zone","phase":"http_request_firewall_custom","rules":[{"action":"block"}]}`,
		"/zones/z1/workers/routes":      `[{"id":"w1","pattern":"example.com/api/*","script":"api"},{"id":"w2","pattern":"example.com/none"}]`,
		"/accounts/acc/workers/workers": `[{"id":"wid","name":"api"}]`,
		"/accounts/acc/workers/scripts/api/settings": `{"bindings":[{"type":"kv_namespace","name":"KV","namespace_id":"k1"},{"type":"queue","name":"Q","queue_name":"jobs"},
			{"type":"plain_text","name":"PASSWORD","text":"hunter2"},{"type":"secret_text","name":"KEY"}]}`,
		"/accounts/acc/workers/domains": `[{"id":"d","hostname":"api.example.com","service":"api","zone_id":"z1"}]`,
		"/accounts/acc/pages/projects": `[{"id":"pid","name":"site","subdomain":"site.pages.dev","domains":["www.example.com"],
			"deployment_configs":{"production":{"env_vars":{"PASSWORD":{"type":"plain_text","value":"hunter2"}}}},"latest_deployment":{"env_vars":{"PASSWORD":{"value":"hunter2"}}}}]`,
		"/accounts/acc/r2/buckets":                   `{"buckets":[{"name":"files"}]}`,
		"/accounts/acc/storage/kv/namespaces":        `[{"id":"k1","title":"cache"}]`,
		"/accounts/acc/d1/database":                  `[{"uuid":"db1","name":"app"}]`,
		"/accounts/acc/queues":                       `[{"queue_id":"q1","queue_name":"jobs"}]`,
		"/accounts/acc/cfd_tunnel":                   `[{"id":"t1","name":"office","status":"down"}]`,
		"/accounts/acc/cfd_tunnel/t1/configurations": `{"source":"cloudflare","config":{"ingress":[{"hostname":"app.example.com","service":"http://localhost:80"}]}}`,
		"/accounts/acc/members": `[{"id":"m1","email":"Ann@example.com","status":"accepted","user":{"first_name":"Ann","last_name":"Lee"},"roles":[{"id":"admin","name":"Administrator"}],
			"policies":[{"access":"allow","permission_groups":[{"id":"admin","name":"Administrator"},{"id":"dns","name":"DNS"}],"resource_groups":[{"id":"g","name":"example.com"}]},{"access":"deny","permission_groups":[{"id":"no","name":"No"}]}]},
			{"id":"m2","email":"bob@example.com","status":"pending","roles":[{"id":"admin","name":"Administrator"}]}]`,
		"/accounts/acc/tokens": `[{"id":"tok","name":"ci","status":"active","policies":[{"effect":"allow","permission_groups":[{"id":"dns-write","name":"DNS Write"}],
			"resources":{"com.cloudflare.api.account.zone.z1":"*","com.cloudflare.api.account.acc":{"com.cloudflare.api.account.zone.*":"*"},"com.cloudflare.api.account.other":"*"}}]},
			{"id":"off","name":"old","status":"disabled"}]`,
		"/accounts/acc/access/groups": `[{"id":"ag","name":"Staff","include":[{"email":{"email":"cat@example.com"}},{"email":{"email":"dan@example.com"}}],"exclude":[{"email":{"email":"dan@example.com"}}]}]`,
		"/accounts/acc/access/apps":   `[{"id":"app","name":"Wiki","domain":"wiki.example.com","type":"self_hosted"}]`,
		"/accounts/acc/access/apps/app/policies": `[{"id":"p1","name":"staff","decision":"allow","include":[{"group":{"id":"ag"}},{"email":{"email":"eve@example.com"}},{"email_domain":{"domain":"Example.com"}},{"everyone":{}},{"geo":{"country_code":"IL"}}]},
			{"id":"p2","name":"never","decision":"deny","include":[{"email":{"email":"mal@example.com"}}]}]`,
		"/accounts/acc/logs/audit": `[{"id":"a1","action":{"type":"create","result":"success","time":"2027-01-01T10:00:00Z","description":"Add record"},"actor":{"email":"ann@example.com"},
			"resource":{"id":"r1","type":"dns_records","product":"dns","request":{"secret":"hunter2"},"response":{"value":"hunter2"}},"zone":{"id":"z1","name":"example.com"},"raw":{"uri":"/x?key=hunter2","method":"POST"}},
			{"id":"a2","action":{"type":"delete","result":"failure","time":"2027-01-01T11:00:00Z"},"actor":{"token_name":"ci"},"resource":{"type":"token"}}]`,
	}
}

type refusal struct {
	status int
	retry  string
}

type api struct {
	*httptest.Server
	answers  map[string]string
	refusals map[string]refusal

	mu    sync.Mutex
	asked map[string]string
}

func serve() *api {
	a := &api{answers: answers(), refusals: map[string]refusal{}, asked: map[string]string{}}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer GinkgoRecover()
		Expect(r.Method).To(Equal(http.MethodGet))
		Expect(r.Header.Get("Authorization")).To(Equal("Bearer " + token))
		a.mu.Lock()
		a.asked[r.URL.Path] = r.URL.RawQuery
		a.mu.Unlock()
		if refused, ok := a.refusals[r.URL.Path]; ok {
			w.Header().Set("Retry-After", refused.retry)
			w.WriteHeader(refused.status)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)
			return
		}
		answer, ok := a.answers[r.URL.Path]
		if !ok {
			answer = `[]`
			if strings.Contains(r.URL.Path, "/settings/") || strings.HasSuffix(r.URL.Path, "/dnssec") {
				answer = `{}`
			}
		}
		_, _ = io.WriteString(w, `{"success":true,"result":`+answer+`}`)
	}))
	DeferCleanup(a.Close)
	return a
}

func (a *api) config(rest string) json.RawMessage {
	return json.RawMessage(`{"endpoint":"` + a.URL + `"` + rest + `}`)
}

type scraped struct {
	protocol.Result
	records []protocol.Record
}

func (a *api) scrape(ctx context.Context, rest, cursor string) (scraped, error) {
	var mu sync.Mutex
	var s scraped
	var err error
	s.Result, err = cloudflare.Scraper{}.Scrape(ctx, protocol.ScrapeRequest{Source: "test", Config: a.config(rest), Credentials: map[string]string{"token": token}, Cursor: cursor}, func(records ...protocol.Record) error {
		mu.Lock()
		defer mu.Unlock()
		for _, record := range records {
			if err := record.Validate(); err != nil {
				return err
			}
			// Cloned as sending it would: the scraper may change it afterwards.
			raw, err := json.Marshal(record)
			if err != nil {
				return err
			}
			var clone protocol.Record
			if err := json.Unmarshal(raw, &clone); err != nil {
				return err
			}
			s.records = append(s.records, clone)
		}
		return nil
	})
	return s, err
}

func (s scraped) config(id string) protocol.Config {
	GinkgoHelper()
	for _, record := range s.records {
		if record.Config != nil && record.Config.ID == id {
			return *record.Config
		}
	}
	Fail("there is no config " + id)
	return protocol.Config{}
}

// lines are the records of a kind that line has something to say of, sorted.
func (s scraped) lines(line func(protocol.Record) string) []string {
	var lines []string
	for _, record := range s.records {
		if text := line(record); text != "" {
			lines = append(lines, text)
		}
	}
	slices.Sort(lines)
	return lines
}

func configIDs(r protocol.Record) string {
	if r.Config == nil {
		return ""
	}
	return strings.TrimPrefix(r.Config.Type, "Cloudflare::") + " " + strings.TrimPrefix(r.Config.ID, "cloudflare://")
}

var _ = Describe("the scraper", func() {
	It("keeps the protocol, and gives away no secret", func(ctx SpecContext) {
		a := serve()
		dir := GinkgoT().TempDir()
		script := "#!/bin/sh\nexec '" + os.Args[0] + "' -test.run='^TestCloudflare$' " + serveArgument + "\n"
		Expect(os.WriteFile(filepath.Join(dir, "config-cloudflare"), []byte(script), 0o700)).To(Succeed())
		binary := protocol.Family().Discover(plugin.SearchPath{Dirs: dir})[0]
		Expect(configtest.Check(ctx, configtest.Options{Binary: binary, Config: a.config(""), Credentials: map[string]string{"token": token}})).To(Succeed())

		s, err := a.scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		raw, err := json.Marshal(s.records)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring("hunter2"))
		Expect(string(raw)).To(ContainSubstring("PASSWORD"))
	})

	It("finds everything there is", func(ctx SpecContext) {
		s, err := serve().scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Errors).To(BeEmpty())
		Expect(s.lines(configIDs)).To(Equal([]string{
			"AccessApplication acc/access-app/app", "Account acc", "D1Database acc/d1/db1",
			"DNSRecord acc/zone/z1/dns/r1", "DNSRecord acc/zone/z1/dns/r2", "DNSRecord acc/zone/z1/dns/r3", "DNSRecord acc/zone/z1/dns/r4",
			"KVNamespace acc/kv/k1", "PagesProject acc/pages/site", "Queue acc/queue/q1", "R2Bucket acc/r2/files", "Ruleset acc/zone/z1/ruleset/s1",
			"Tunnel acc/tunnel/t1", "Worker acc/worker/api", "Zone acc/zone/z1", "Zone acc/zone/z2",
		}))
	})

	It("describes a zone with its settings", func(ctx SpecContext) {
		s, err := serve().scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		zone := s.config("cloudflare://acc/zone/z1")
		Expect(zone.Config).To(MatchJSON(`{"id":"z1","name":"example.com","status":"active","paused":false,"plan":{"name":"Pro"},
			"settings":{"ssl":"strict","min_tls_version":"1.2","always_use_https":"on"},"dnssec":{"status":"active"}}`))
		zone.Config = nil
		Expect(zone).To(Equal(protocol.Config{ID: "cloudflare://acc/zone/z1", Type: "Cloudflare::Zone", Name: "example.com", Class: "Zone", Status: "active", Health: "healthy",
			Aliases: []string{"z1"}, Tags: map[string]string{"account": "Acme"}, Parents: []protocol.Ref{{Type: "Cloudflare::Account", ID: "cloudflare://acc"}}}))
	})

	It("relates records, Workers and what they use", func(ctx SpecContext) {
		s, err := serve().scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		var related []string
		for _, record := range s.records {
			if record.Config != nil {
				for _, r := range record.Config.Relationships {
					related = append(related, fmt.Sprintf("%s %s %s%s", record.Config.Name, r.Name, r.Related.ID, r.Related.Scraper))
				}
			}
		}
		Expect(related).To(ConsistOf(
			"CNAME app.example.com DNSRecordTarget cloudflare://acc/tunnel/t1",
			"AAAA api.example.com DNSRecordTarget cloudflare://acc/worker/api",
			"A old.example.com DNSRecordTarget 192.0.2.1all",
			"api WorkerKVNamespace cloudflare://acc/kv/k1",
			"api WorkerQueue cloudflare://acc/queue-name/jobs",
			"api WorkerRouteZone cloudflare://acc/zone/z1",
		))
		Expect(s.config("cloudflare://acc/queue/q1").Aliases).To(ContainElement("cloudflare://acc/queue-name/jobs"))
	})

	It("says who can use what", func(ctx SpecContext) {
		s, err := serve().scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		names := map[string]string{}
		for _, r := range s.records {
			switch {
			case r.User != nil:
				names[r.User.Aliases[0]] = r.User.Name
			case r.Group != nil:
				names[r.Group.Aliases[0]] = r.Group.Name
			case r.Role != nil:
				names[r.Role.Aliases[0]] = r.Role.Name
			}
		}
		Expect(s.lines(func(r protocol.Record) string {
			if r.Access == nil {
				return ""
			}
			return strings.Join([]string{names[r.Access.User+r.Access.Group], names[r.Access.Role], strings.TrimPrefix(r.Access.Config.ID, "cloudflare://"), r.Access.Source}, " | ")
		})).To(Equal([]string{
			"*@example.com | Access allow | acc/access-app/app | cloudflare-access-policy: staff",
			"Ann Lee | Administrator | acc | cloudflare-member",
			"Ann Lee | DNS | acc | cloudflare-member: example.com",
			"Anyone matching geo | Access allow | acc/access-app/app | cloudflare-access-policy: staff",
			"Everyone | Access allow | acc/access-app/app | cloudflare-access-policy: staff",
			"Staff | Access allow | acc/access-app/app | cloudflare-access-policy: staff",
			"ci | DNS Write | acc | cloudflare-api-token",
			"ci | DNS Write | acc/zone/z1 | cloudflare-api-token",
			"eve@example.com | Access allow | acc/access-app/app | cloudflare-access-policy: staff",
		}))
		Expect(s.lines(func(r protocol.Record) string {
			if r.Membership == nil {
				return ""
			}
			return names[r.Membership.User] + " in " + names[r.Membership.Group]
		})).To(Equal([]string{"cat@example.com in Staff"}))
	})

	// sources are those of the access that a user or group has to a config.
	sources := func(s scraped, who, config string) []string {
		return s.lines(func(r protocol.Record) string {
			if r.Access == nil || !strings.HasSuffix(r.Access.User+r.Access.Group, who) || r.Access.Config.ID != "cloudflare://"+config {
				return ""
			}
			return r.Access.Source
		})
	}

	It("does not take a token for a zone to be one for the account", func(ctx SpecContext) {
		a := serve()
		policy := func(resource string) string {
			return `{"effect":"allow","permission_groups":[{"id":"dns-write","name":"DNS Write"}],"resources":{"` + resource + `":"*"}}`
		}
		zone := func(id string) string { return policy("com.cloudflare.api.account.zone." + id) }
		a.answers["/accounts/acc/tokens"] = `[{"id":"some","name":"some","status":"active","policies":[` + zone("z9") + `,` + zone("z8") + `,` + zone("z1") + `]},
			{"id":"every","name":"every","status":"active","policies":[` + zone("z9") + `,` + zone("*") + `]},
			{"id":"bucket","name":"bucket","status":"active","policies":[` + policy("com.cloudflare.edge.r2.bucket.acc_default_files") + `]}]`
		s, err := a.scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sources(s, "/token/some", "acc")).To(Equal([]string{"cloudflare-api-token: only zone z8, zone z9"}))
		Expect(sources(s, "/token/some", "acc/zone/z1")).To(Equal([]string{"cloudflare-api-token"}))
		Expect(sources(s, "/token/every", "acc")).To(Equal([]string{"cloudflare-api-token"}))
		Expect(sources(s, "/token/bucket", "acc")).To(Equal([]string{"cloudflare-api-token: only edge.r2.bucket.acc_default_files"}))

		s, err = a.scrape(ctx, `,"include":["access"]`, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sources(s, "/token/some", "acc")).To(Equal([]string{"cloudflare-api-token: only zone example.com, zone z8, zone z9"}))
	})

	It("says when a policy lets in fewer than it seems to", func(ctx SpecContext) {
		a := serve()
		a.answers["/accounts/acc/access/apps/app/policies"] = `[
			{"id":"p1","name":"required","decision":"allow","include":[{"everyone":{}},{"email":{"email":"eve@example.com"}}],"require":[{"email_domain":{"domain":"example.com"}}]},
			{"id":"p2","name":"excluded","decision":"allow","include":[{"group":{"id":"ag"}},{"email":{"email":"fay@example.com"}}],"exclude":[{"email":{"email":"mal@example.com"}}]},
			{"id":"p3","name":"open","decision":"allow","include":[{"email":{"email":"eve@example.com"}}]}]`
		s, err := a.scrape(ctx, `,"include":["access"]`, "")
		Expect(err).NotTo(HaveOccurred())
		const policy = "cloudflare-access-policy: "
		Expect(sources(s, "/everyone", "acc/access-app/app")).To(Equal([]string{policy + "required (with further conditions)"}))
		Expect(sources(s, "/access-group/ag", "acc/access-app/app")).To(Equal([]string{policy + "excluded (with further conditions)"}))
		Expect(sources(s, "fay@example.com", "acc/access-app/app")).To(Equal([]string{policy + "excluded"}))
		Expect(sources(s, "eve@example.com", "acc/access-app/app")).To(Equal([]string{policy + "open"}), "config-db stores one, and that is the wider")
	})

	It("keeps where it got to in the audit log when it cannot read the accounts", func(ctx SpecContext) {
		a := serve()
		const cursor = `{"acc":"2027-01-01T00:00:00Z","gone":"2027-01-01T00:00:00Z"}`
		s, err := a.scrape(ctx, `,"include":["zones"]`, cursor)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Cursor).To(MatchJSON(cursor))
		a.refusals["/accounts"] = refusal{status: http.StatusForbidden}
		s, err = a.scrape(ctx, "", cursor)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Errors).To(HaveLen(1))
		Expect(s.Cursor).To(MatchJSON(cursor))
	})

	It("goes on after an audit entry that it cannot use", func(ctx SpecContext) {
		a := serve()
		a.answers["/accounts/acc/logs/audit"] = `[{"id":"untimed","action":{"type":"create"}},{"action":{"type":"create","time":"2027-01-01T10:00:00Z"}},{"id":"good","action":{"type":"create","time":"2027-01-01T10:00:00Z"}}]`
		s, err := a.scrape(ctx, `,"include":["audit"]`, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Errors).To(Equal([]protocol.ResourceError{
			{Resource: `audit entry "untimed" of Acme`, Message: "it needs an ID and a time"},
			{Resource: `audit entry "" of Acme`, Message: "it needs an ID and a time"},
		}))
		Expect(s.lines(func(r protocol.Record) string {
			if r.Change == nil {
				return ""
			}
			return r.Change.ID
		})).To(Equal([]string{"good"}))
		Expect(s.Cursor).NotTo(BeEmpty())
	})

	It("does not read routes without the zones that they relate to", func(ctx SpecContext) {
		a := serve()
		_, err := a.scrape(ctx, `,"include":["platform"]`, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(a.asked).NotTo(HaveKey("/zones/z1/workers/routes"))
	})

	It("reads the audit log, and goes on from there", func(ctx SpecContext) {
		a := serve()
		before := time.Now().UTC().Truncate(time.Second)
		s, err := a.scrape(ctx, `,"auditLog":{"since":"2d"}`, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.lines(func(r protocol.Record) string {
			if r.Change == nil {
				return ""
			}
			return strings.Join([]string{r.Change.ID, r.Change.Type, r.Change.Summary, r.Change.Severity, r.Change.CreatedBy, r.Change.Config.ID}, " | ")
		})).To(Equal([]string{
			"a1 | DnsRecordsCreate | Add record | info | ann@example.com | cloudflare://acc/zone/z1",
			"a2 | TokenDelete | delete token (failure) | low | ci | cloudflare://acc",
		}))
		since := func() time.Time {
			GinkgoHelper()
			query, err := http.NewRequest(http.MethodGet, "/?"+a.asked["/accounts/acc/logs/audit"], nil)
			Expect(err).NotTo(HaveOccurred())
			at, err := time.Parse(time.RFC3339, query.URL.Query().Get("since"))
			Expect(err).NotTo(HaveOccurred())
			return at
		}
		Expect(since()).To(BeTemporally("~", before.Add(-48*time.Hour), 5*time.Second))
		_, err = a.scrape(ctx, "", s.Cursor)
		Expect(err).NotTo(HaveOccurred())
		Expect(since()).To(BeTemporally("~", before.Add(-10*time.Minute), 5*time.Second))

		a.refusals["/accounts/acc/logs/audit"] = refusal{status: http.StatusForbidden}
		failed, err := a.scrape(ctx, "", s.Cursor)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed.Cursor).To(Equal(s.Cursor))
	})

	It("reads only what is included, of the zones that are named", func(ctx SpecContext) {
		a := serve()
		s, err := a.scrape(ctx, `,"include":["zones"],"zones":["*.COM"]`, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.lines(configIDs)).To(Equal([]string{"Account acc", "DNSRecord acc/zone/z1/dns/r1", "DNSRecord acc/zone/z1/dns/r2", "DNSRecord acc/zone/z1/dns/r3", "DNSRecord acc/zone/z1/dns/r4", "Zone acc/zone/z1"}))
		for path := range a.asked {
			Expect(path).To(Or(Equal("/accounts"), Equal("/zones"), HavePrefix("/zones/z1/")))
			Expect(path).NotTo(Or(ContainSubstring("workers"), ContainSubstring("rulesets")))
		}
	})

	It("goes on without what the token cannot read, and says how to do without it", func(ctx SpecContext) {
		a := serve()
		a.refusals["/accounts/acc/d1/database"] = refusal{status: http.StatusForbidden}
		s, err := a.scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Errors).To(Equal([]protocol.ResourceError{{Resource: "D1 databases of Acme", Reason: plugin.ReasonDenied,
			Message: `cloudflare: HTTP 403, code 10000: Authentication error (the token needs the permission "D1 Read", or leave "platform" out of include)`}}))
		Expect(s.lines(configIDs)).To(HaveLen(15))
	})

	It("asks for another token when this one is not accepted", func(ctx SpecContext) {
		a := serve()
		a.refusals["/accounts"] = refusal{status: http.StatusUnauthorized}
		_, err := a.scrape(ctx, "", "")
		Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonAuthRequired))
	})

	It("stops at the rate limit, and says until when", func(ctx SpecContext) {
		a := serve()
		a.refusals["/zones/z1/dns_records"] = refusal{status: http.StatusTooManyRequests, retry: "120"}
		s, err := a.scrape(ctx, "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.RateLimitedUntil).To(HaveValue(BeTemporally("~", time.Now().Add(2*time.Minute), 10*time.Second)))
		Expect(s.Cursor).To(BeEmpty())
	})

	DescribeTable("refuses a config that it cannot do", func(ctx SpecContext, rest, message string) {
		a := serve()
		_, err := a.scrape(ctx, rest, "")
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("with a part that is not one", `,"include":["dns"]`, `"dns", which is not one of zones, platform`),
		Entry("with a wrong pattern", `,"zones":["["]`, "is not a pattern"),
		Entry("with a wrong time", `,"auditLog":{"since":"soon"}`, "auditLog.since"),
		Entry("with an account that is not there", `,"accounts":["Other"]`, "none of them is one to scrape"),
		Entry("with an unknown key", `,"zone":"x"`, `unknown field "zone"`),
	)

	It("describes each key of its config", func() {
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		Expect(json.Unmarshal(cloudflare.Scraper{}.Info().Schema, &schema)).To(Succeed())
		delete(schema.Properties, "token") // the host takes it out
		raw, err := json.Marshal(cloudflare.Config{})
		Expect(err).NotTo(HaveOccurred())
		var keys map[string]any
		Expect(json.Unmarshal(raw, &keys)).To(Succeed())
		for key := range keys {
			Expect(schema.Properties).To(HaveKey(key))
		}
		Expect(schema.Properties).To(HaveLen(len(keys)))
	})
})
