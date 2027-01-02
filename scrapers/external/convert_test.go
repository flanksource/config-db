package external

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/live/protocol"
)

var _ = Describe("an analysis", func() {
	It("is of a config of this scrape, or of another scraper", func() {
		own := convertAnalysis(protocol.Analysis{Config: protocol.Ref{Type: "Fake::Server", ID: "prod"}})
		Expect([]any{own.ConfigType, own.ExternalID, own.ExternalConfigs}).To(Equal([]any{"Fake::Server", "prod", []v1.ExternalID(nil)}))

		other := convertAnalysis(protocol.Analysis{Config: protocol.Ref{ID: "192.0.2.1", Scraper: protocol.AnyScraper}})
		Expect([]any{other.ConfigType, other.ExternalID, other.ExternalConfigs}).To(Equal([]any{"", "", []v1.ExternalID{{ExternalID: "192.0.2.1", ScraperID: "all"}}}))
	})
})
