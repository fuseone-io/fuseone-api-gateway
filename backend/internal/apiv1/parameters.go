// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1

import (
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/model"
)

// The contract uses the hyphenated UUID representation. uuid.Parse alone
// also accepts raw hex, braces and URNs.
func singleUUID(values []string) (uuid.UUID, bool) {
	if len(values) != 1 || len(values[0]) != 36 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(values[0])
	return id, err == nil
}

// Check the query before the console handler applies defaults. The page
// must describe the actual rows returned and its offset must fit in an int.
func listParameters(c *gin.Context) {
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid query string"))
		return
	}
	positive := func(key string, fallback int) int {
		if !q.Has(key) {
			return fallback
		}
		if len(q[key]) != 1 {
			return 0
		}
		n, err := strconv.Atoi(q.Get(key))
		if err != nil {
			return 0
		}
		return n
	}
	page, size := positive("page", 1), positive("page_size", 50)
	if page < 1 || size < 1 || size > 100 || page-1 > math.MaxInt/size {
		c.AbortWithStatusJSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid page or page_size"))
		return
	}
	if id, present := q["api_group_id"]; present {
		if _, valid := singleUUID(id); !valid {
			c.AbortWithStatusJSON(http.StatusBadRequest, model.NewErrorResponse("BAD_REQUEST", "Invalid api_group_id"))
			return
		}
	}
	c.Next()
}
