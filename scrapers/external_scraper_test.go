package scrapers

import (
	gocontext "context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/flanksource/commons-db/connection/crd"
	connectionplugin "github.com/flanksource/commons-db/connection/plugin"
	dbtypes "github.com/flanksource/commons-db/types"
	dutymodels "github.com/flanksource/duty/models"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sTypes "k8s.io/apimachinery/pkg/types"

	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/db"
	"github.com/flanksource/config-db/db/models"
	"github.com/flanksource/config-db/live/configtest"
	"github.com/flanksource/config-db/scrapers/external"
)

// pluginToken is what the fake connection plugin answers.
const pluginToken = "token-of-the-plugin"

const connectionArgument = "fake-connection-plugin"

// serveIfPlugin makes this process a fake plugin when a script of installPlugins ran it.
func serveIfPlugin() {
	configtest.ServeIfFake()
	if os.Args[len(os.Args)-1] != connectionArgument {
		return
	}
	if err := connectionplugin.Serve(gocontext.Background(), fakeConnections{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// fakeConnections has connection://fakecloud/<any name>.
type fakeConnections struct{}

func (fakeConnections) Info() connectionplugin.Info {
	return connectionplugin.Info{Type: "fakecloud", Label: "Fake cloud"}
}

func (fakeConnections) List(gocontext.Context, connectionplugin.ListRequest) (connectionplugin.ListResponse, error) {
	return connectionplugin.ListResponse{}, nil
}

func (fakeConnections) Describe(_ gocontext.Context, reference connectionplugin.Reference) (connectionplugin.Entry, error) {
	return connectionplugin.Entry{Ref: reference.String(), Name: reference.Name, Type: "http"}, nil
}

func (fakeConnections) Resolve(_ gocontext.Context, reference connectionplugin.Reference) (connectionplugin.Resolved, error) {
	if reference.Name == "denied" {
		return connectionplugin.Resolved{}, connectionplugin.Refuse(connectionplugin.ReasonDenied, "nobody approved it")
	}
	return connectionplugin.Resolved{Connection: crd.ConnectionSpec{HTTP: &crd.ConnectionHTTP{Bearer: dbtypes.EnvVar{ValueStatic: pluginToken}}}}, nil
}

// installPlugins makes the plugins those of a mode, in place of any that run.
func installPlugins(mode string) {
	GinkgoHelper()
	Expect(external.Stop()).To(Succeed())
	dir := GinkgoT().TempDir()
	Expect(configtest.Install(dir, "TestRunScrapers", mode)).To(Succeed())
	script := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^TestRunScrapers$' %s\n", os.Args[0], connectionArgument)
	Expect(os.WriteFile(filepath.Join(dir, "connection-fakecloud"), []byte(script), 0o700)).To(Succeed())
	GinkgoT().Setenv("CONFIG_PLUGINS_DIR", dir)
	GinkgoT().Setenv("CONNECTION_PLUGINS_DIR", dir)
	DeferCleanup(external.Stop)
}

func externalConfig(config string) v1.ScrapeConfig {
	return v1.ScrapeConfig{ObjectMeta: metav1.ObjectMeta{Name: "external-" + uuid.NewString()[:8], Namespace: "default"},
		Spec: v1.ScraperSpec{External: []v1.External{{Scraper: "fake", Config: json.RawMessage(config)}}}}
}

var _ = Describe("external scrapers", func() {
	Describe("credentials", func() {
		// scrapeWith is the document that a plugin that gives its credential away made.
		scrapeWith := func(token string) v1.ScrapeResults {
			GinkgoHelper()
			installPlugins(configtest.ModeEchoes)
			config := externalConfig(`{"environment":"prod","token":` + token + `}`)
			return external.Scraper{}.Scrape(api.NewScrapeContext(DefaultContext).WithScrapeConfig(&config))
		}
		document := func(results v1.ScrapeResults) string {
			GinkgoHelper()
			Expect(results.Errors()).To(BeEmpty())
			return results[0].Config.(string)
		}

		It("come from a connection plugin", func() {
			Expect(document(scrapeWith(`"connection://fakecloud/prod"`))).To(MatchJSON(`{"token":"` + pluginToken + `"}`))
			Expect(document(scrapeWith(`{"valueFrom":{"connection":"connection://fakecloud/prod"}}`))).To(MatchJSON(`{"token":"` + pluginToken + `"}`))
		})

		It("come from a stored connection", func() {
			stored := dutymodels.Connection{ID: uuid.New(), Name: "stored-cloud", Namespace: "default", Type: dutymodels.ConnectionTypeHTTP, Password: "stored-token", Source: dutymodels.SourceUI}
			Expect(DefaultContext.DB().Create(&stored).Error).To(Succeed())
			DeferCleanup(func() { Expect(DefaultContext.DB().Delete(&stored).Error).To(Succeed()) })
			Expect(document(scrapeWith(`"connection://default/stored-cloud"`))).To(MatchJSON(`{"token":"stored-token"}`))
			Expect(document(scrapeWith(`"connection://stored-cloud"`))).To(MatchJSON(`{"token":"stored-token"}`))
		})

		It("come from a secret, or are written out", func() {
			Expect(document(scrapeWith(`{"valueFrom":{"secretKeyRef":{"name":"test-secret","key":"foo"}}}`))).To(MatchJSON(`{"token":"secret"}`))
			Expect(document(scrapeWith(`"plain"`))).To(MatchJSON(`{"token":"plain"}`))
		})

		It("are refused when two things answer to their name", func() {
			stored := dutymodels.Connection{ID: uuid.New(), Name: "both", Namespace: "fakecloud", Type: dutymodels.ConnectionTypeHTTP, Password: "stored-token", Source: dutymodels.SourceUI}
			Expect(DefaultContext.DB().Create(&stored).Error).To(Succeed())
			DeferCleanup(func() { Expect(DefaultContext.DB().Delete(&stored).Error).To(Succeed()) })
			Expect(scrapeWith(`"connection://fakecloud/both"`).Errors()).To(ConsistOf(ContainSubstring("names both a stored connection")))
		})

		DescribeTable("fail the scrape without being shown", func(token, message string) {
			results := scrapeWith(token)
			Expect(results).To(HaveLen(1))
			Expect(results[0].Partial).To(BeTrue())
			Expect(results[0].Error).To(MatchError(And(ContainSubstring("config.token"), ContainSubstring(message))))
			Expect(results[0].Error.Error()).NotTo(ContainSubstring("hunter2"))
		},
			Entry("when a plugin refuses", `"connection://fakecloud/denied"`, "nobody approved it"),
			Entry("when there is no such connection", `"connection://default/missing"`, "no such connection"),
			Entry("when duty cannot read the source", `{"valueFrom":{"keychain":"keychain://service/account"}}`, "cannot read a credential from keychain://service/account"),
			Entry("when it is not an EnvVar", `{"secret":"hunter2"}`, "neither a string nor an EnvVar"),
		)
	})

	It("says what is wrong with the config, and with a scraper that is not there", func() {
		installPlugins(configtest.ModeGood)
		config := externalConfig(`{"environment":"prod","token":"t","enviroment":"x"}`)
		config.Spec.External = append(config.Spec.External, v1.External{Scraper: "missing"})
		results := external.Scraper{}.Scrape(api.NewScrapeContext(DefaultContext).WithScrapeConfig(&config))
		Expect(results.Errors()).To(ConsistOf(ContainSubstring(`unknown field "enviroment"`), ContainSubstring("no config-missing executable")))
	})

	Describe("saving", Ordered, func() {
		const environment = "external-save"
		var config v1.ScrapeConfig
		var scraper dutymodels.ConfigScraper

		BeforeAll(func() {
			config = externalConfig(`{"environment":"` + environment + `","token":"t"}`)
			// Anything not seen in the last scrape is stale at once.
			config.Spec.Retention.StaleItemAge = "1ms"
			var err error
			scraper, err = config.ToModel()
			Expect(err).NotTo(HaveOccurred())
			scraper.Source = dutymodels.SourceUI
			Expect(DefaultContext.DB().Create(&scraper).Error).To(Succeed())
			config.SetUID(k8sTypes.UID(scraper.ID.String()))
		})

		AfterAll(func() {
			tx := DefaultContext.DB()
			ids := tx.Model(&models.ConfigItem{}).Select("id").Where("scraper_id = ?", scraper.ID)
			for _, statement := range []string{"DELETE FROM config_access WHERE scraper_id = ?", "DELETE FROM external_user_groups WHERE scraper_id = ?",
				"DELETE FROM external_users WHERE scraper_id = ?", "DELETE FROM external_groups WHERE scraper_id = ?", "DELETE FROM external_roles WHERE scraper_id = ?",
				"DELETE FROM config_relationships WHERE scraper_id = ?"} {
				Expect(tx.Exec(statement, scraper.ID).Error).To(Succeed())
			}
			Expect(tx.Exec("DELETE FROM config_changes WHERE config_id IN (?)", ids).Error).To(Succeed())
			Expect(tx.Exec("DELETE FROM config_analysis WHERE config_id IN (?)", ids).Error).To(Succeed())
			Expect(tx.Exec("UPDATE config_items SET parent_id = NULL WHERE scraper_id = ?", scraper.ID).Error).To(Succeed())
			Expect(tx.Exec("DELETE FROM config_items WHERE scraper_id = ?", scraper.ID).Error).To(Succeed())
			Expect(tx.Delete(&scraper).Error).To(Succeed())
			db.ExternalUserCache.Flush()
		})

		run := func(mode string) *ScrapeOutput {
			GinkgoHelper()
			installPlugins(mode)
			db.ExternalUserCache.Flush()
			out, err := RunScraper(api.NewScrapeContext(DefaultContext).WithScrapeConfig(&config))
			Expect(err).NotTo(HaveOccurred())
			return out
		}
		type state struct {
			Configs       []string
			Relationships []string
			Access        []string
			Memberships   int64
			Changes       []string
			Findings      int64
		}
		stored := func() state {
			GinkgoHelper()
			var s state
			tx := DefaultContext.DB()
			Expect(tx.Raw(`SELECT c.type || ' ' || c.name || ' ' || COALESCE(p.name, '-') || ' ' || c.config::text FROM config_items c LEFT JOIN config_items p ON p.id = c.parent_id
				WHERE c.scraper_id = ? AND c.deleted_at IS NULL ORDER BY 1`, scraper.ID).Scan(&s.Configs).Error).To(Succeed())
			Expect(tx.Raw(`SELECT c.name || ' ' || r.relation || ' ' || d.name || ' of ' || d.scraper_id || ' ' || d.external_id[1] FROM config_relationships r JOIN config_items c ON c.id = r.config_id JOIN config_items d ON d.id = r.related_id
				WHERE r.scraper_id = ? AND r.deleted_at IS NULL ORDER BY 1`, scraper.ID).Scan(&s.Relationships).Error).To(Succeed())
			Expect(tx.Raw(`SELECT c.name || ' ' || COALESCE(u.name, '') || COALESCE(g.name, '') || ' ' || r.name FROM config_access a JOIN config_items c ON c.id = a.config_id
				LEFT JOIN external_users u ON u.id = a.external_user_id LEFT JOIN external_groups g ON g.id = a.external_group_id JOIN external_roles r ON r.id = a.external_role_id
				WHERE a.scraper_id = ? AND a.deleted_at IS NULL ORDER BY 1`, scraper.ID).Scan(&s.Access).Error).To(Succeed())
			Expect(tx.Raw(`SELECT COUNT(*) FROM external_user_groups WHERE scraper_id = ? AND deleted_at IS NULL`, scraper.ID).Scan(&s.Memberships).Error).To(Succeed())
			Expect(tx.Raw(`SELECT ch.change_type || ' ' || ch.summary FROM config_changes ch JOIN config_items c ON c.id = ch.config_id
				WHERE c.scraper_id = ? AND c.deleted_at IS NULL AND ch.external_change_id IS NOT NULL ORDER BY 1`, scraper.ID).Scan(&s.Changes).Error).To(Succeed())
			Expect(tx.Raw(`SELECT COUNT(*) FROM config_analysis a JOIN config_items c ON c.id = a.config_id WHERE c.scraper_id = ?`, scraper.ID).Scan(&s.Findings).Error).To(Succeed())
			return s
		}
		cursorLabel := func(out *ScrapeOutput) string { return out.Results[0].Labels["cursor"] }
		var first state

		It("stores all that was scraped", func() {
			Expect(run(configtest.ModeGood).Results.Errors()).To(BeEmpty())
			first = stored()
			Expect(first).To(Equal(state{
				Configs:       []string{`Fake::Database db ` + environment + ` {"engine": "fake"}`, `Fake::Server ` + environment + ` - {"size": 9007199254740993}`},
				Relationships: []string{"db ServerDatabase " + environment + " of " + scraper.ID.String() + " " + environment},
				Access:        []string{"db Ann Reader", environment + " DBAs Reader"},
				Memberships:   1,
				Changes:       []string{"Restarted ann restarted it"},
				Findings:      1,
			}))
		})

		It("stores nothing twice, and goes on from where it got to", func() {
			Expect(cursorLabel(run(configtest.ModeGood))).To(Equal("+"))
			Expect(stored()).To(Equal(first))
			Expect(cursorLabel(run(configtest.ModeGood))).To(Equal("++"))
		})

		It("takes nothing away after a scrape that failed in part, or as a whole", func() {
			// The environment that is scraped now is another one, so all there was is missing.
			other := config
			other.Spec.External = []v1.External{{Scraper: "fake", Config: json.RawMessage(`{"environment":"external-other","token":"t"}`)}}
			installPlugins(configtest.ModePartial)
			out, err := RunScraper(api.NewScrapeContext(DefaultContext).WithScrapeConfig(&other))
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Results.Errors()).To(ConsistOf(ContainSubstring("backups: permission denied")))
			after := stored()
			Expect(after.Configs).To(ContainElements(first.Configs))
			Expect(after.Access).To(ContainElements(first.Access))
			of := " of " + scraper.ID.String() + " external-other"
			// A trigger stores the hard one, for a new parent. Saving a whole scrape takes
			// it away again, with every relationship that is not in its results.
			Expect(after.Relationships).To(ConsistOf("db ServerDatabase external-other"+of, "external-other hard db"+of+"/db", first.Relationships[0]))
			Expect(after.Memberships).To(BeEquivalentTo(1))

			Expect(run(configtest.ModeFails).Results.Errors()).To(ConsistOf(ContainSubstring("the server is down")))
			Expect(stored()).To(Equal(after))
		})

		It("says when it can go on after the rate limit", func() {
			before := stored()
			out := run(configtest.ModeRateLimited)
			Expect(lo.FromPtr(out.RateLimitResetAt)).To(BeTemporally("==", configtest.RateLimitedUntil))
			Expect(stored()).To(Equal(before))
		})

		It("takes away what a whole scrape no longer has", func() {
			Expect(run(configtest.ModeGood).Results.Errors()).To(BeEmpty())
			Expect(stored()).To(Equal(first))
			Expect(strings.Join(stored().Configs, " ")).NotTo(ContainSubstring("external-other"))
		})
	})
})
