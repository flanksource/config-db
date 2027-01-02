package graph

import (
	gocontext "context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"

	"github.com/flanksource/clicky/jsonrpc"
	"github.com/flanksource/duty/models"
	"github.com/flanksource/duty/query"
	"github.com/flanksource/duty/types"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"

	v1 "github.com/flanksource/config-db/api/v1"
	"github.com/flanksource/config-db/scrapers/github"
)

var _ = Describe("serving the graph", Ordered, func() {
	var server *httptest.Server
	var handler jsonrpc.Handler

	BeforeAll(func() {
		scraper := models.ConfigScraper{ID: uuid.New(), Name: "graph-test", Namespace: "default", Spec: "{}", Source: models.SourceConfigFile}
		Expect(DefaultContext.DB().Create(&scraper).Error).To(Succeed())
		config := func(configType, name string, under ...models.ConfigItem) models.ConfigItem {
			item := models.ConfigItem{
				ID: uuid.New(), Type: &configType, Name: &name, ConfigClass: "Test", ScraperID: lo.ToPtr(scraper.ID.String()),
				Config: lo.ToPtr(`{"token": "hunter2"}`), Tags: types.JSONStringMap{"account": "acme"},
				Path: strings.Join(lo.Map(under, func(c models.ConfigItem, _ int) string { return c.ID.String() }), "."),
			}
			Expect(DefaultContext.DB().Create(&item).Error).To(Succeed())
			return item
		}
		config("Cloudflare::Worker", "shop", config("Cloudflare::Account", "acme"))

		e := echo.New()
		RegisterRoutes(DefaultContext, e)
		server = httptest.NewServer(e)
		DeferCleanup(server.Close)
		handler = NewHandler(DefaultContext, "test")
	})

	post := func(body string) (int, string) {
		GinkgoHelper()
		response, err := http.Post(server.URL+"/graph/v1/entities", "application/json", strings.NewReader(body))
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = response.Body.Close() }()
		answer, err := io.ReadAll(response.Body)
		Expect(err).ToNot(HaveOccurred())
		return response.StatusCode, strings.TrimSpace(string(answer))
	}
	rpc := func(method, params string) (string, error) {
		result, err := handler(gocontext.Background(), method, json.RawMessage(params))
		if err != nil {
			return "", err
		}
		answer, err := json.Marshal(result)
		return string(answer), err
	}

	It("gives the same answer over HTTP and JSON-RPC, without what is in the config", func() {
		asked := `{"entities": [{"type": "Cloudflare::Worker", "id": "acme/shop"}, {"type": "Cloudflare::Worker", "id": "acme/gone"}]}`
		status, overHTTP := post(asked)
		Expect(status).To(Equal(http.StatusOK))
		Expect(overHTTP).ToNot(ContainSubstring("hunter2"))

		var answer EntitiesResponse
		Expect(json.Unmarshal([]byte(overHTTP), &answer)).To(Succeed())
		Expect(answer.Entities).To(HaveLen(2))
		Expect(answer.Entities[0].Entity.Parents).To(Equal([]query.CedarUID{{Type: "Cloudflare::Account", ID: "acme"}}))
		Expect(answer.Entities[1].Entity).To(BeNil())

		Expect(rpc(MethodEntities, asked)).To(Equal(overHTTP))
	})

	It("gives the schema over both", func() {
		response, err := http.Get(server.URL + "/graph/v1/schema?types=Cloudflare::*")
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = response.Body.Close() }()
		overHTTP, err := io.ReadAll(response.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(overHTTP)).To(ContainSubstring("entity Worker in [Cloudflare::Account, RBAC::Scope]"))

		overRPC, err := rpc(MethodSchema, `{"types": ["Cloudflare::*"]}`)
		Expect(err).ToNot(HaveOccurred())
		var answer SchemaResponse
		Expect(json.Unmarshal([]byte(overRPC), &answer)).To(Succeed())
		Expect(answer.Schema).To(Equal(string(overHTTP)))
	})

	DescribeTable("refuses over both", func(body, reason string) {
		status, answer := post(body)
		Expect(status).To(Equal(http.StatusBadRequest))
		Expect(answer).To(ContainSubstring(reason))
		_, err := rpc(MethodEntities, body)
		Expect(err).To(MatchError(ContainSubstring(reason)))
	},
		Entry("no names", `{}`, "ask for 1 to 100 entities, not 0"),
		Entry("too many", `{"entities": [`+strings.TrimSuffix(strings.Repeat(`{"type": "a", "id": "b"},`, MaxEntities+1), ",")+`]}`, "not 101"),
		Entry("half a name", `{"entities": [{"type": "Cloudflare::Worker"}]}`, "entity 0 needs a type and an id"),
		Entry("an unknown field", `{"entity": []}`, "unknown field"),
	)

	It("says what it speaks, and refuses what it doesn't", func() {
		Expect(rpc("initialize", `{}`)).To(MatchJSON(`{"protocol": "flanksource.graph/v1", "version": "test"}`))
		_, err := rpc("graph/delete", `{}`)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("docs/resource-graph.md", func() {
	It("has examples that the server's own types read", func() {
		document, err := os.ReadFile("../docs/resource-graph.md")
		Expect(err).ToNot(HaveOccurred())
		examples := regexp.MustCompile("(?s)```json\n(.*?)```").FindAllStringSubmatch(string(document), -1)
		Expect(examples).To(HaveLen(3))
		for i, into := range []any{&query.CedarEntity{}, &EntitiesRequest{}, &EntitiesResponse{}} {
			decoder := json.NewDecoder(strings.NewReader(examples[i][1]))
			decoder.DisallowUnknownFields()
			Expect(decoder.Decode(into)).To(Succeed(), examples[i][1])
		}
	})
})

// Every type that is a constant somewhere has a name in Cedar that only it has.
var _ = Describe("config types", func() {
	It("keep apart in Cedar", func() {
		known := []string{
			v1.AWSRegion, v1.AWSAvailabilityZone, v1.AWSAccount, v1.AWSEC2Instance, v1.AWSRDSInstance, v1.AWSS3Bucket,
			github.ConfigTypeOrganization, github.ConfigTypeRepository, github.ConfigTypeWorkflow, github.ConfigTypeAppInstallation,
		}
		Expect(lo.Uniq(lo.Map(known, func(t string, _ int) string { return query.CedarType(t) }))).To(HaveLen(len(known)))
	})
})
