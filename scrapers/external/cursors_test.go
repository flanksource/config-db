package external

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestExternal(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "External scrapers")
}

var _ = Describe("cursors", func() {
	It("are kept once the results are saved", func() {
		key := cursorKey{scraper: "saved", plugin: "fake"}
		Expect(cursors.start(key)).To(BeEmpty())
		cursors.reached(key, "one")
		Expect(cursors.start(key)).To(BeEmpty(), "the results were not saved")
		Saved("saved")
		Expect(cursors.start(key)).To(BeEmpty(), "the scrape that was saved reached nothing")

		cursors.reached(key, "two")
		Saved("another")
		Saved("saved")
		Expect(cursors.start(key)).To(Equal("two"))
	})

	It("are not kept for a scraper without an ID", func() {
		key := cursorKey{plugin: "fake"}
		cursors.reached(key, "one")
		Saved("")
		Expect(cursors.start(key)).To(BeEmpty())
	})
})
