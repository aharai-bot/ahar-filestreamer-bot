package routes

import (
	_ "embed"
	"net/http"

	"EverythingSuckz/fsb/internal/commands"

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
}
