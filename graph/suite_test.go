package graph

import (
	"testing"

	"github.com/flanksource/duty/context"
	"github.com/flanksource/duty/tests/setup"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

var DefaultContext context.Context

var _ = ginkgo.BeforeSuite(func() {
	DefaultContext = setup.BeforeSuiteFn(setup.WithoutDummyData)
})

var _ = ginkgo.AfterSuite(setup.AfterSuiteFn)

func TestGraph(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Graph")
}
