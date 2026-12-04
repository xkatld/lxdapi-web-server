package response

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

const BODY_LIMIT_EXCEEDED_KEY = "_body_limit_exceeded"

type Response struct {
	Code int         `json:"code"`
	Msg  string      `json:"msg"`
	Data interface{} `json:"data,omitempty"`
}

func MarkBodyLimitExceeded(c *gin.Context) {
	if c != nil {
		c.Set(BODY_LIMIT_EXCEEDED_KEY, true)
	}
}

func IsBodyLimitExceeded(c *gin.Context) bool {
	if c == nil {
		return false
	}
	exceeded, exists := c.Get(BODY_LIMIT_EXCEEDED_KEY)
	if !exists {
		return false
	}
	flag, ok := exceeded.(bool)
	return ok && flag
}

func BodyTooLarge(c *gin.Context) {
	if c == nil {
		return
	}
	c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, Response{
		Code: http.StatusRequestEntityTooLarge,
		Msg:  "请求体过大",
	})
}

func Success(c *gin.Context, data interface{}) {
	if IsBodyLimitExceeded(c) {
		BodyTooLarge(c)
		return
	}
	c.JSON(200, Response{
		Code: 200,
		Msg:  "success",
		Data: data,
	})
}

func Error(c *gin.Context, code int, msg string) {
	if IsBodyLimitExceeded(c) {
		BodyTooLarge(c)
		return
	}
	c.JSON(200, Response{
		Code: code,
		Msg:  msg,
	})
}

func ErrorWithData(c *gin.Context, code int, msg string, data interface{}) {
	if IsBodyLimitExceeded(c) {
		BodyTooLarge(c)
		return
	}
	c.JSON(200, Response{
		Code: code,
		Msg:  msg,
		Data: data,
	})
}

