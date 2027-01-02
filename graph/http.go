package graph

import (
	"encoding/json"
	"net/http"
	"strings"

	dutyAPI "github.com/flanksource/duty/api"
	"github.com/flanksource/duty/context"
	"github.com/labstack/echo/v4"
	"github.com/samber/lo"
)

// maxRequestBytes is ample for MaxEntities names.
const maxRequestBytes = 256 << 10

// RegisterRoutes serves the graph under /graph/v1. config-db has no sign-in of its own: Mission Control forwards
// /config/graph to it for callers that may read the catalog.
func RegisterRoutes(ctx context.Context, e *echo.Echo) {
	e.POST("/graph/v1/entities", func(c echo.Context) error {
		request, err := decode[EntitiesRequest](json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, maxRequestBytes)))
		if err != nil {
			return dutyAPI.WriteError(c, err)
		}
		answer, err := entities(ctx.Wrap(c.Request().Context()), request)
		if err != nil {
			return dutyAPI.WriteError(c, err)
		}
		return c.JSON(http.StatusOK, answer)
	})

	e.GET("/graph/v1/schema", func(c echo.Context) error {
		types := lo.Compact(strings.Split(c.QueryParam("types"), ","))
		answer, err := schema(ctx.Wrap(c.Request().Context()), SchemaRequest{Types: types})
		if err != nil {
			return dutyAPI.WriteError(c, err)
		}
		return c.String(http.StatusOK, answer.Schema)
	})
}
