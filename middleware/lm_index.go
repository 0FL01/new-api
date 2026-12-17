package middleware

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

var indexLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type indexQuery struct {
	Q       string   `json:"q"`
	Recency *int     `json:"recency,omitempty"`
	Domains []string `json:"domains,omitempty"`
}

type indexCommands struct {
	SearchQuery []indexQuery `json:"search_query"`
	Length      string       `json:"response_length"`
}

func (cmd indexCommands) valid() bool {
	if len(cmd.SearchQuery) != 1 || (cmd.Length != "short" && cmd.Length != "medium" && cmd.Length != "long") {
		return false
	}
	query := cmd.SearchQuery[0]
	if strings.TrimSpace(query.Q) == "" || len(query.Q) > 8000 || len(query.Domains) > 20 {
		return false
	}
	if query.Recency != nil && (*query.Recency < 1 || *query.Recency > 36500) {
		return false
	}
	for _, domain := range query.Domains {
		if len(domain) > 253 || !strings.Contains(domain, ".") {
			return false
		}
		for label := range strings.SplitSeq(domain, ".") {
			if !indexLabel.MatchString(label) {
				return false
			}
		}
	}
	return true
}

// IndexQuery constructs a single typed search. The server supplies a routing
// name for channel selection and token ACLs, never a user-supplied generation body.
func IndexQuery(route string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Commands indexCommands `json:"commands"`
		}
		if c.ContentType() != "application/json" || c.Request.URL.RawQuery != "" {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
		if err := common.UnmarshalBodyReusable(c, &in); err != nil || !in.Commands.valid() {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		body, err := common.Marshal(gin.H{"id": common.GetUUID(), "model": route, "commands": in.Commands})
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		storage, err := common.CreateBodyStorage(body)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		common.CleanupBodyStorage(c)
		c.Set(common.KeyBodyStorage, storage)
		c.Set(common.KeyRequestBody, nil)
		c.Request.Body = io.NopCloser(storage)
		c.Request.ContentLength = int64(len(body))
		ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
