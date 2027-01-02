package host_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/config-db/live/configtest"
	"github.com/flanksource/config-db/live/host"
	"github.com/flanksource/config-db/live/protocol"
)

func TestHost(t *testing.T) {
	configtest.ServeIfFake()
	RegisterFailHandler(Fail)
	RunSpecs(t, "Scraper plugins")
}

func install(mode string) []plugin.Binary {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	Expect(configtest.Install(dir, "TestHost", mode)).To(Succeed())
	return protocol.Family().Discover(plugin.SearchPath{Dirs: dir})
}

func open(binaries []plugin.Binary) *host.Registry {
	registry := host.Open(host.Options{Host: "test", Binaries: binaries})
	DeferCleanup(registry.Close)
	return registry
}

var _ = Describe("scraper plugins", func() {
	request := protocol.ScrapeRequest{Source: "prod", Config: json.RawMessage(`{"environment":"prod"}`), Credentials: map[string]string{"token": "hunter2"}, Cursor: "7"}

	It("keeps the protocol", func(ctx SpecContext) {
		Expect(configtest.Check(ctx, configtest.Options{Binary: install(configtest.ModeGood)[0], Config: request.Config, Credentials: request.Credentials})).To(Succeed())
	})

	DescribeTable("is caught", func(ctx SpecContext, mode string, message any) {
		err := configtest.Check(ctx, configtest.Options{Binary: install(mode)[0], Config: request.Config, Credentials: request.Credentials})
		Expect(err).To(MatchError(message))
	},
		Entry("when it was cut short", configtest.ModeRateLimited, "the scrape was cut short by a rate limit, until 2100-01-01T00:00:00Z"),
		Entry("when it fails on an unknown key for another reason", configtest.ModeLenient, HavePrefix("scrape: a config with an unknown key is refused, but not for that key: ")),
		Entry("when it names a config that it did not send", configtest.ModeStray, `an analysis names Fake::Server "gone", which was not sent`),
	)

	It("is caught putting a credential in a record", func(ctx SpecContext) {
		err := configtest.Check(ctx, configtest.Options{Binary: install(configtest.ModeEchoes)[0], Config: request.Config, Credentials: request.Credentials})
		Expect(err).To(MatchError("record 0 has the credential token"))
	})

	It("is caught with a parent of a type it does not declare", func(ctx SpecContext) {
		err := configtest.Check(ctx, configtest.Options{Binary: install(configtest.ModeMisplaced)[0], Config: request.Config, Credentials: request.Credentials})
		Expect(err).To(MatchError("Fake::Database prod/db has a parent of the type Fake::Server, which initialize does not declare for it"))
	})

	It("describes its scraper", func(ctx SpecContext) {
		registry := open(install(configtest.ModeGood))
		Expect(registry.Types()).To(Equal([]string{"fake"}))
		Expect(registry.Info(ctx, "fake")).To(And(HaveField("Protocol", protocol.Protocol), HaveField("Credentials", []string{"token"}),
			HaveField("ConfigTypes", []protocol.ConfigType{{Type: "Fake::Server"}, {Type: "Fake::Database", Parents: []string{"Fake::Server"}}})))
	})

	It("returns what was scraped, and where to go on", func(ctx SpecContext) {
		scraped, err := open(install(configtest.ModeGood)).Scrape(ctx, "fake", request)
		Expect(err).NotTo(HaveOccurred())
		Expect(scraped.Result).To(Equal(protocol.Result{Cursor: "7+"}))
		Expect(scraped.Records).To(HaveLen(10))
		Expect(scraped.Records[0].Config.Labels).To(Equal(map[string]string{"cursor": "7"}))
		Expect(string(scraped.Records[0].Config.Config)).To(Equal(`{"size":9007199254740993}`))
	})

	It("takes more than fits in a frame", func(ctx SpecContext) {
		scraped, err := open(install(configtest.ModeMany)).Scrape(ctx, "fake", request)
		Expect(err).NotTo(HaveOccurred())
		Expect(scraped.Records).To(HaveLen(10 + configtest.Many))
	})

	It("keeps what was read when some of it could not be", func(ctx SpecContext) {
		scraped, err := open(install(configtest.ModePartial)).Scrape(ctx, "fake", request)
		Expect(err).NotTo(HaveOccurred())
		Expect(scraped.Errors).To(Equal([]protocol.ResourceError{{Resource: "backups", Message: "permission denied", Reason: plugin.ReasonDenied}}))
		Expect(scraped.Records).To(HaveLen(10))
	})

	DescribeTable("fails, and is not taken for a scrape of nothing", func(ctx SpecContext, mode, message string) {
		_, err := open(install(mode)).Scrape(ctx, "fake", request)
		Expect(err).To(MatchError(ContainSubstring(message)))
		Expect(err.Error()).NotTo(ContainSubstring("hunter2"))
	},
		Entry("when it crashes", configtest.ModeCrash, "exit status 7"),
		Entry("when it says so", configtest.ModeFails, "the server is down"),
		Entry("when a record is too big", configtest.ModeHuge, "Fake::Server prod is"),
		Entry("when it is another scraper", configtest.ModeMisnamed, `it says "other"`),
	)

	It("says which key it does not know", func(ctx SpecContext) {
		wrong := request
		wrong.Config = json.RawMessage(`{"environmnet":"prod"}`)
		_, err := open(install(configtest.ModeGood)).Scrape(ctx, "fake", wrong)
		Expect(err).To(MatchError(ContainSubstring(`unknown field "environmnet"`)))
	})

	It("stops a scrape that is cancelled, and can scrape again", func(ctx SpecContext) {
		registry := open(install(configtest.ModeHangs))
		Expect(registry.Info(ctx, "fake")).NotTo(BeZero())
		for range 2 {
			short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			_, err := registry.Scrape(short, "fake", request)
			cancel()
			Expect(err).To(MatchError(context.DeadlineExceeded))
		}
	})

	DescribeTable("refuses a plugin made without this package", func(ctx SpecContext, answers []string, message string) {
		dir := GinkgoT().TempDir()
		script := "#!/bin/sh\n"
		for _, answer := range answers {
			script += "read -r line\nrun=$(printf '%s' \"$line\" | sed -n 's/.*\"runId\":\"\\([A-Z0-9]*\\)\".*/\\1/p')\nprintf '" + answer + "' \"$run\"\n"
		}
		Expect(os.WriteFile(filepath.Join(dir, "config-fake"), []byte(script+"read -r line\n"), 0o700)).To(Succeed())
		_, err := open(protocol.Family().Discover(plugin.SearchPath{Dirs: dir})).Scrape(ctx, "fake", request)
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("of another version", []string{`{"jsonrpc":"2.0","id":1,"result":{"protocol":"flanksource.config/v2","type":"fake"}}\n%.0s`}, "update the older of the two"),
		Entry("that lost a record", []string{hello, `{"jsonrpc":"2.0","id":2,"result":{"records":1}}\n%.0s`}, "sent 1 records, and 0 arrived"),
		Entry("with a record of two kinds", []string{hello, `{"jsonrpc":"2.0","method":"config/records","params":{"runId":"%s","records":[{}]}}\n{"jsonrpc":"2.0","id":2,"result":{"records":1}}\n`}, "a record is one thing, and this is 0"),
	)

	It("says where a scraper that is not there was looked for", func(ctx SpecContext) {
		_, err := open(nil).Scrape(ctx, "acme", request)
		Expect(err).To(MatchError(`there is no scraper "acme": no config-acme executable is in CONFIG_PLUGINS_DIR or $PATH`))
	})

	It("depends on nothing else of config-db, for others to use it", func() {
		out, err := exec.Command("go", "list", "-deps", "../...").Output()
		Expect(err).NotTo(HaveOccurred())
		for _, dependency := range strings.Fields(string(out)) {
			Expect(dependency).NotTo(ContainSubstring("flanksource/duty"))
			if strings.HasPrefix(dependency, "github.com/flanksource/config-db") {
				Expect(dependency).To(HavePrefix("github.com/flanksource/config-db/live/"))
			}
		}
	})
})

// hello is a plugin's answer to initialize.
const hello = `{"jsonrpc":"2.0","id":1,"result":{"protocol":"flanksource.config/v1","type":"fake","schema":{},"configTypes":[{"type":"Fake::Server"}]}}\n%.0s`
