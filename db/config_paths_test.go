package db

import (
	"strings"

	"github.com/flanksource/config-db/api"
	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/db/models"
	dutymodels "github.com/flanksource/duty/models"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// placed is where a config item was saved in the hierarchy, in names.
type placed struct {
	Parent string
	Path   string
}

var _ = Describe("config paths", func() {
	var ctx api.ScrapeContext
	var scraperID uuid.UUID

	scrape := func(spec v1.ScraperSpec) {
		scraperID = uuid.New()
		Expect(DefaultContext.DB().Create(&dutymodels.ConfigScraper{
			ID: scraperID, Name: "config-paths-" + scraperID.String(), Namespace: "default",
			Spec: "{}", Source: dutymodels.SourceConfigFile,
		}).Error).ToNot(HaveOccurred())
		DeferCleanup(func() {
			Expect(DefaultContext.DB().Exec("UPDATE config_items SET parent_id = NULL WHERE scraper_id = ?", scraperID).Error).ToNot(HaveOccurred())
			Expect(DefaultContext.DB().Exec("DELETE FROM config_items WHERE scraper_id = ?", scraperID).Error).ToNot(HaveOccurred())
			Expect(DefaultContext.DB().Delete(&dutymodels.ConfigScraper{}, "id = ?", scraperID).Error).ToNot(HaveOccurred())
		})

		var err error
		ctx, err = api.NewScrapeContext(DefaultContext).WithScrapeConfig(&v1.ScrapeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "config-paths", Namespace: "default", UID: k8stypes.UID(scraperID.String())},
			Spec:       spec,
		}).InitTempCache()
		Expect(err).ToNot(HaveOccurred())
	}

	item := func(name string, edit ...func(*v1.ScrapeResult)) v1.ScrapeResult {
		result := v1.ScrapeResult{
			ID: "paths/" + name, Type: "Example::Thing", ConfigClass: "Thing", Name: name,
			Config: map[string]any{"name": name},
		}
		for _, e := range edit {
			e(&result)
		}
		return result
	}
	key := func(name string) v1.ConfigExternalKey {
		return v1.ConfigExternalKey{Type: "Example::Thing", ExternalID: "paths/" + name}
	}
	under := func(parents ...string) func(*v1.ScrapeResult) {
		return func(r *v1.ScrapeResult) {
			r.Parents = lo.Map(parents, func(p string, _ int) v1.ConfigExternalKey { return key(p) })
		}
	}
	holding := func(children ...string) func(*v1.ScrapeResult) {
		return func(r *v1.ScrapeResult) {
			r.Children = lo.Map(children, func(c string, _ int) v1.ConfigExternalKey { return key(c) })
		}
	}

	hierarchy := func() map[string]placed {
		var items []models.ConfigItem
		Expect(DefaultContext.DB().Where("scraper_id = ?", scraperID).Find(&items).Error).ToNot(HaveOccurred())
		names := lo.SliceToMap(items, func(i models.ConfigItem) (string, string) { return i.ID, lo.FromPtr(i.Name) })
		return lo.SliceToMap(items, func(i models.ConfigItem) (string, placed) {
			path := lo.FilterMap(strings.Split(i.Path, "."), func(id string, _ int) (string, bool) { return names[id], id != "" })
			return lo.FromPtr(i.Name), placed{Parent: names[lo.FromPtr(i.ParentID)], Path: strings.Join(path, ".")}
		})
	}

	DescribeTable("are built whatever the scraper", func(spec v1.ScraperSpec) {
		scrape(spec)
		_, err := SaveResults(ctx, []v1.ScrapeResult{
			item("leaf", under("middle")), item("middle", under("root")), item("root"),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(hierarchy()).To(Equal(map[string]placed{
			"root": {}, "middle": {Parent: "root", Path: "root"}, "leaf": {Parent: "middle", Path: "root.middle"},
		}))
	},
		Entry("kubernetes", v1.ScraperSpec{Kubernetes: []v1.Kubernetes{{}}}),
		Entry("github", v1.ScraperSpec{GitHub: []v1.GitHub{{}}}),
		Entry("gcp", v1.ScraperSpec{GCP: []v1.GCP{{}}}),
		Entry("full mode", v1.ScraperSpec{Full: true, File: []v1.File{{}}}),
	)

	It("include a parent that lists the item as its child", func() {
		scrape(v1.ScraperSpec{GCP: []v1.GCP{{}}})
		_, err := SaveResults(ctx, []v1.ScrapeResult{
			item("root"), item("project", under("root"), holding("bucket")), item("bucket", under("root")), item("object", under("bucket")),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(hierarchy()).To(Equal(map[string]placed{
			"root": {}, "project": {Parent: "root", Path: "root"},
			"bucket": {Parent: "project", Path: "root.project"},
			"object": {Parent: "bucket", Path: "root.project.bucket"},
		}))
	})

	It("keep the parent that listed an item when an incremental scrape sees only the item", func() {
		scrape(v1.ScraperSpec{Kubernetes: []v1.Kubernetes{{}}})
		all := []v1.ScrapeResult{item("root"), item("project", under("root"), holding("bucket")), item("bucket", under("root"))}
		_, err := SaveResults(ctx, all)
		Expect(err).ToNot(HaveOccurred())

		changed := item("bucket", under("root"), func(r *v1.ScrapeResult) { r.Config = map[string]any{"name": "bucket", "size": 2} })
		_, err = SaveResults(ctx.AsIncrementalScrape(), []v1.ScrapeResult{changed})
		Expect(err).ToNot(HaveOccurred())
		Expect(hierarchy()["bucket"]).To(Equal(placed{Parent: "project", Path: "root.project"}))
	})

	It("end where items name each other as parents", func() {
		scrape(v1.ScraperSpec{GitHub: []v1.GitHub{{}}})
		_, err := SaveResults(ctx, []v1.ScrapeResult{item("a", under("b")), item("b", under("a"))})
		Expect(err).ToNot(HaveOccurred())
		Expect(hierarchy()).To(HaveLen(2))
	})
})
