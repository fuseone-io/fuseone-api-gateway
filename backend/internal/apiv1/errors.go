// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package apiv1

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fuseone/api-gateway/internal/model"
)

// loggedMax bounds how much of a hidden answer is logged.
const loggedMax = 2048

// HideServerErrors answers a server failure (5xx) with its status and a
// generic error alone, whatever the handler wrote: a message of the store
// or of the database is not the client's to read. What the handler wrote
// goes to the log. Refusals (4xx) and successes pass as they are. A panic
// is answered as a 500 too, and goes on to the recovery around the API.
func HideServerErrors(logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		w := &hiding{ResponseWriter: c.Writer}
		c.Writer = w
		defer func() {
			c.Writer = w.ResponseWriter
			if p := recover(); p != nil {
				if !w.ResponseWriter.Written() {
					if !w.hidden {
						w.hidden, w.status = true, http.StatusInternalServerError
					}
					answer(c, w, logger)
				}
				panic(p)
			}
		}()
		c.Next()
		if w.hidden {
			answer(c, w, logger)
		}
	}
}

// answer logs the failure w held back and sends its generic answer.
func answer(c *gin.Context, w *hiding, logger *zap.Logger) {
	logger.Error("server failure answered to the client without its detail",
		zap.String("method", c.Request.Method), zap.String("path", c.FullPath()),
		zap.Int("status", w.status), zap.String("response", string(w.held)))
	code, message := "INTERNAL", "Internal error"
	switch w.status {
	case http.StatusBadGateway:
		code, message = "GATEWAY_UNAVAILABLE", "The gateway configuration could not be reached"
	case http.StatusServiceUnavailable:
		code, message = "UNAVAILABLE", "Service unavailable"
	}
	body, _ := json.Marshal(model.NewErrorResponse(code, message))
	h := w.ResponseWriter.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(body)
}

// hiding holds back the body of a 5xx answer, and keeps its start for the
// log.
type hiding struct {
	gin.ResponseWriter
	hidden bool
	status int
	held   []byte
}

func (w *hiding) WriteHeader(code int) {
	if code >= http.StatusInternalServerError {
		w.hidden, w.status = true, code
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

// WriteHeaderNow sends the status but for a failure, sent once replaced.
func (w *hiding) WriteHeaderNow() {
	if !w.hidden {
		w.ResponseWriter.WriteHeaderNow()
	}
}

// Flush sends nothing of a failure held back.
func (w *hiding) Flush() {
	if !w.hidden {
		w.ResponseWriter.Flush()
	}
}

func (w *hiding) Write(b []byte) (int, error) {
	if w.hidden {
		if room := loggedMax - len(w.held); room > 0 {
			w.held = append(w.held, b[:min(room, len(b))]...)
		}
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *hiding) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

// Status is the failure's status while it is held back.
func (w *hiding) Status() int {
	if w.hidden {
		return w.status
	}
	return w.ResponseWriter.Status()
}

// Written: a held-back failure counts as written, so no handler writes
// another answer after it.
func (w *hiding) Written() bool {
	return w.hidden || w.ResponseWriter.Written()
}
