package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"

	"github.com/google/go-github/v73/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Answers as api.github.com documents these endpoints: 30 alerts unless per_page says otherwise,
// 100 at most, and the next page only through the Link header. Other parameters are ignored.
func alertServer(total int, linkParam string, requests *[]url.Values) *GitHubClient {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer GinkgoRecover()
		query := r.URL.Query()
		*requests = append(*requests, query)

		size := 30
		if perPage, err := strconv.Atoi(query.Get("per_page")); err == nil {
			size = min(perPage, 100)
		}
		start := 0
		if position, err := strconv.Atoi(query.Get(linkParam)); err == nil {
			start = position
			if linkParam == "page" {
				start = (position - 1) * size
			}
		}

		alerts := []map[string]any{}
		for number := start + 1; number <= min(start+size, total); number++ {
			alerts = append(alerts, map[string]any{"number": number})
		}
		if end := start + size; end < total {
			next := end
			if linkParam == "page" {
				next = end/size + 1
			}
			w.Header().Set("Link", fmt.Sprintf(`<https://api.github.com%s?per_page=%d&%s=%d>; rel="next"`, r.URL.Path, size, linkParam, next))
		}
		Expect(json.NewEncoder(w).Encode(alerts)).To(Succeed())
	}))
	DeferCleanup(server.Close)

	client := github.NewClient(nil)
	baseURL, err := url.Parse(server.URL + "/")
	Expect(err).ToNot(HaveOccurred())
	client.BaseURL = baseURL
	return &GitHubClient{Client: client, owner: "acme", repo: "widgets"}
}

var _ = Describe("security alert paging", func() {
	fetchers := map[string]func(*GitHubClient, SpecContext) (int, error){
		"Dependabot": func(client *GitHubClient, ctx SpecContext) (int, error) {
			alerts, err := client.GetDependabotAlerts(ctx, AlertListOptions{State: "open", PerPage: 100})
			return len(alerts), err
		},
		"code scanning": func(client *GitHubClient, ctx SpecContext) (int, error) {
			alerts, err := client.GetCodeScanningAlerts(ctx, AlertListOptions{State: "open", PerPage: 100})
			return len(alerts), err
		},
		"secret scanning": func(client *GitHubClient, ctx SpecContext) (int, error) {
			alerts, err := client.GetSecretScanningAlerts(ctx, AlertListOptions{State: "open", PerPage: 100})
			return len(alerts), err
		},
	}

	for source, fetch := range fetchers {
		for _, linkParam := range []string{"after", "page"} {
			It(fmt.Sprintf("reads every %s alert when GitHub links pages by %s", source, linkParam), func(ctx SpecContext) {
				var requests []url.Values
				client := alertServer(250, linkParam, &requests)

				count, err := fetch(client, ctx)

				Expect(err).ToNot(HaveOccurred())
				Expect(count).To(Equal(250))
				Expect(requests).To(HaveLen(3))
				for _, query := range requests {
					Expect(query["per_page"]).To(Equal([]string{"100"}))
					Expect(query.Get("state")).To(Equal("open"))
				}
			})
		}
	}
})
