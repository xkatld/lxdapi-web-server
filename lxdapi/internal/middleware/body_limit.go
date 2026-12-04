package middleware

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"lxdapi/pkg/response"
)

const (
	DEFAULT_MAX_BODY_BYTES int64 = 4 << 20
	API_MAX_BODY_BYTES     int64 = 1 << 20
	AUTH_MAX_BODY_BYTES    int64 = 64 << 10

	RAW_BODY_CONTEXT_KEY   = "_body_limit_raw_body"
	BODY_LIMIT_CONTEXT_KEY = "_body_limit_max_bytes"
)

type body_limit_reader struct {
	ctx    *gin.Context
	reader io.ReadCloser
}

func (r *body_limit_reader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil {
		var max_err *http.MaxBytesError
		if errors.As(err, &max_err) {
			response.MarkBodyLimitExceeded(r.ctx)
			r.ctx.Abort()
		}
	}
	return n, err
}

func (r *body_limit_reader) Close() error {
	return r.reader.Close()
}

func ApplyBodyLimit(c *gin.Context, max_bytes int64) bool {
	if c == nil || max_bytes <= 0 {
		return true
	}
	if c.Request.ContentLength > max_bytes {
		response.BodyTooLarge(c)
		c.Abort()
		return false
	}
	if current, exists := c.Get(BODY_LIMIT_CONTEXT_KEY); exists {
		if current_limit, ok := current.(int64); ok && current_limit == max_bytes {
			return true
		}
	}
	raw_body := c.Request.Body
	if stored, exists := c.Get(RAW_BODY_CONTEXT_KEY); exists {
		if body, ok := stored.(io.ReadCloser); ok {
			raw_body = body
		}
	} else if raw_body != nil {
		c.Set(RAW_BODY_CONTEXT_KEY, raw_body)
	}
	c.Set(BODY_LIMIT_CONTEXT_KEY, max_bytes)
	if raw_body != nil {
		c.Request.Body = &body_limit_reader{
			ctx:    c,
			reader: http.MaxBytesReader(c.Writer, raw_body, max_bytes),
		}
	}
	return true
}

func BodyLimit(max_bytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !ApplyBodyLimit(c, max_bytes) {
			return
		}
		c.Next()
		if response.IsBodyLimitExceeded(c) && !c.Writer.Written() {
			response.BodyTooLarge(c)
		}
	}
}
