package routes

import (
	"context"
	_ "embed"
	"net/http"
	"os"
	"time"

	"EverythingSuckz/fsb/internal/commands"
	"EverythingSuckz/fsb/internal/dl"

	"github.com/gin-gonic/gin"
)

//go:embed pages/get.html
var getPage []byte

func (e *allRoutes) LoadDownloader(r *Route) {
	r.Engine.GET("/get", func(ctx *gin.Context) {
		ctx.Header("X-Frame-Options", "DENY")
		ctx.Data(http.StatusOK, "text/html; charset=utf-8", getPage)
	})
	r.Engine.POST("/api/me/download", withUser(func(ctx *gin.Context, uid int64) {
		var in struct {
			URL     string `json:"url"`
			Quality string `json:"quality"`
		}
		if err := ctx.ShouldBindJSON(&in); err != nil {
			bad(ctx, http.StatusBadRequest, "bad request")
			return
		}
		if err := commands.StartDownload(uid, in.URL, in.Quality); err != nil {
			bad(ctx, http.StatusBadRequest, err.Error())
			return
		}
		ctx.JSON(http.StatusAccepted, gin.H{"ok": true})
	}))
	r.Engine.GET("/api/me/job", withUser(func(ctx *gin.Context, uid int64) {
		ctx.JSON(http.StatusOK, commands.Status(uid))
	}))
	r.Engine.DELETE("/api/me/job", withUser(func(ctx *gin.Context, uid int64) {
		ctx.JSON(http.StatusOK, gin.H{"ok": commands.CancelDownload(uid)})
	}))
	r.Engine.GET("/api/me/search", withUser(func(ctx *gin.Context, uid int64) {
		q := ctx.Query("q")
		if q == "" || !authLimiter.Allow("search:"+ctx.ClientIP(), 20, 10*time.Minute) {
			bad(ctx, http.StatusTooManyRequests, "type something, or wait a little")
			return
		}
		dir, err := os.MkdirTemp("", "web-")
		if err != nil {
			bad(ctx, http.StatusInternalServerError, "no temporary space")
			return
		}
		defer os.RemoveAll(dir)
		tctx, cancel := context.WithTimeout(ctx.Request.Context(), time.Minute)
		defer cancel()
		res, err := dl.List(tctx, dir, "ytsearch8:"+q, 8)
		if err != nil {
			bad(ctx, http.StatusBadGateway, err.Error())
			return
		}
		ctx.JSON(http.StatusOK, gin.H{"results": res, "channels": commands.Channels(uid)})
	}))
}
