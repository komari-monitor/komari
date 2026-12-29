package api

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/trafficledger"
	v2 "github.com/komari-monitor/komari/protocol/v2"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
)

// publicClientsWSMaxFrameBytes caps inbound messages on the public /api/clients
// WebSocket, which only accepts short "get" / "get <uuid>" commands.
const publicClientsWSMaxFrameBytes int64 = 4 << 10 // 4 KiB

func GetClients(c *gin.Context) {
	// 升级到ws
	if !IsWebSocketUpgrade(c) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Require WebSocket upgrade"})
		return
	}
	// Upgrade the HTTP connection to a WebSocket connection
	conn, err := UpgradeSafeConn(c, EnableWebSocketCompression)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Failed to upgrade to WebSocket." + err.Error()})
		return
	}
	defer conn.Close()
	conn.SetReadLimit(publicClientsWSMaxFrameBytes)

	session, _ := c.Cookie("session_token")
	_, err = accounts.GetUserBySession(session)
	isLogin := err == nil
	hiddenMap := map[string]bool{}

	// 仅在未登录时需要 Hidden 信息做过滤
	if !isLogin {
		var hiddenClients []models.Client
		db := dbcore.GetDBInstance()
		_ = db.Select("uuid").Where("hidden = ?", true).Find(&hiddenClients).Error
		for _, cli := range hiddenClients {
			hiddenMap[cli.UUID] = true
		}
	}

	// 请求
	for {
		resp := struct {
			Online []string             `json:"online"` // 已建立连接的客户端uuid列表
			Data   map[string]v2.Report `json:"data"`   // 最后上报的数据
		}{Online: []string{}, Data: map[string]v2.Report{}}

		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		message := string(data)

		uuID := ""
		if message != "get" { // 非请求全部内容
			if strings.HasPrefix(message, "get ") {
				uuID = strings.TrimSpace(strings.TrimPrefix(message, "get "))
			} else {
				conn.WriteJSON(gin.H{"status": "error", "error": "Invalid message"})
				continue
			}
		}

		// 在线客户端uuid列表（WebSocket 与非 WebSocket）
		for _, key := range agent_runtime.GetAllOnlineUUIDs() {
			if !isLogin && hiddenMap[key] {
				continue
			}
			if uuID != "" && key != uuID {
				continue
			}
			resp.Online = append(resp.Online, key)
		}

		//过往节点数据信息
		agent_runtime.CopyLatestReportsInto(resp.Data, func(key string) bool {
			if !isLogin && hiddenMap[key] {
				return false
			}
			if uuID != "" && key != uuID {
				return false
			}
			return true
		})
		for key, report := range resp.Data {
			report.UUID = "" // 不暴露 uuid
			traffic := trafficledger.ResolveDisplay(key, report.Network.TotalUp, report.Network.TotalDown)
			report.Network.TotalUp = traffic.Up
			report.Network.TotalDown = traffic.Down
			if report.CPU.Usage == 0 {
				report.CPU.Usage = 0.01
			}
			resp.Data[key] = report
		}

		if err := conn.WriteJSON(gin.H{"status": "success", "data": resp}); err != nil {
			return
		}
	}
}
