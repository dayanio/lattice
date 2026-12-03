package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/metrics"
	"github.com/alatticeio/lattice/internal/server/dex"
	"github.com/alatticeio/lattice/internal/server/dto"
	"github.com/alatticeio/lattice/internal/server/models"
	"github.com/alatticeio/lattice/internal/server/server/middleware"
	"github.com/alatticeio/lattice/internal/server/service"
	serverutils "github.com/alatticeio/lattice/internal/server/utils"
	"github.com/alatticeio/lattice/internal/web"
	"github.com/alatticeio/lattice/pkg/utils/resp"

	"github.com/gin-gonic/gin"
)

var ipLimiter = middleware.NewIPRateLimiter()

func (s *Server) apiRouter() error {
	// HTTPS redirect — must be the first middleware to catch plain HTTP before any processing
	s.Use(s.httpsRedirect())
	// Security headers
	s.Use(middleware.SecurityHeaders())
	// CORS handling (for Vite dev environment) — MUST be before rate limiter
	// to avoid blocking OPTIONS preflight requests.
	s.Use(middleware.CORSMiddleware())
	// Global rate limit: 100 req/min per IP, burst 200
	s.Use(ipLimiter.Middleware(100.0/60, 200))
	// Audit middleware: records all non-GET write operations
	s.Use(middleware.AuditMiddleware(s.auditService))

	// Dex OIDC is optional: skips initialization when providerUrl is empty, registers a degraded handler.
	if s.cfg.Dex.ProviderUrl != "" {
		dexSvc, err := dex.NewDex(service.NewUserService(s.store))
		if err != nil {
			s.logger.Warn("Dex init failed, /auth/callback will return 503", "err", err)
			s.GET("/auth/callback", func(c *gin.Context) {
				c.JSON(503, gin.H{"error": "Dex OIDC provider not available"})
			})
		} else {
			s.GET("/auth/callback", dexSvc.Login)
		}
	} else {
		s.logger.Warn("dex.providerUrl is empty, Dex OIDC disabled")
		s.GET("/auth/callback", func(c *gin.Context) {
			c.JSON(503, gin.H{"error": "Dex OIDC is not configured"})
		})
	}
	// Health check — used by K8s readiness/liveness probes
	s.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})

	// Attach monitoring — the engine's counters live in the VictoriaMetrics
	// registry (internal/metrics); serving client_golang's empty default
	// registry made every counter invisible to scrapes.
	s.GET("/metrics", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		metrics.WritePrometheus(c.Writer)
	})
	api := s.Group("/api/v1")
	{
		// Network management (Namespace) — workspace-scoped, requires membership
		netApi := api.Group("")
		netApi.Use(s.middleware.WorkspaceAuthMiddleware(dto.RoleViewer))
		{
			netApi.POST("/networks", CreateNetwork)   // Create a new network
			netApi.GET("/networks", s.ListNetworks)   // Get network list
			netApi.GET("/networks/peers", s.GetPeers) // Get all machines under this network
		}
	}

	tokenApi := s.Group("/api/v1/token")
	tokenApi.Use(s.middleware.WorkspaceAuthMiddleware(dto.RoleViewer))
	{
		tokenApi.POST("/generate", s.generateToken())
		tokenApi.DELETE("/:token", s.rmToken())
		tokenApi.GET("/list", s.listTokens())
	}

	peerApi := s.Group("/api/v1/peers")
	peerApi.Use(s.middleware.WorkspaceAuthMiddleware(dto.RoleViewer))
	{
		peerApi.GET("/list", s.listPeers)
		peerApi.PUT("/update", s.updatePeer)
		peerApi.PUT("/:name/disable", s.disablePeer)
		peerApi.PUT("/:name/enable", s.enablePeer)
		peerApi.PUT("/:name/approval", s.middleware.WorkspaceAuthMiddleware(dto.RoleAdmin), s.setPeerApproval)
		peerApi.DELETE("/:name", s.deletePeerHandler)
		peerApi.POST("/:name/advertised-routes", s.setAdvertisedRoutes)
		peerApi.POST("/:name/route-selection", s.setRouteSelection)
		peerApi.GET("/:name/route-selection", s.listRouteSelections)
	}

	publishApi := s.Group("/api/v1/publish")
	publishApi.Use(s.middleware.WorkspaceAuthMiddleware(dto.RoleViewer))
	{
		publishApi.GET("/list", s.listPublishes)
		publishApi.POST("", s.createPublish)
		publishApi.DELETE("/:name", s.middleware.WorkspaceAuthMiddleware(dto.RoleAdmin), s.deletePublish)
	}

	policyApi := s.Group("/api/v1/policies")
	policyApi.Use(s.middleware.WorkspaceAuthMiddleware(dto.RoleViewer))
	{
		policyApi.GET("/list", s.listPolicies)
		policyApi.PUT("/update", s.createOrUpdatePolicy)
		policyApi.POST("/create", s.createOrUpdatePolicy)
		policyApi.POST("/preview", s.handlePreviewPolicy())
		policyApi.GET("/export", s.handleExportPolicies())
		policyApi.POST("/import", s.handleImportPolicies())
		policyApi.GET("/status", s.handlePolicyDeliveryStatus())
		policyApi.GET("/flows/stats", s.handlePolicyFlowStats())
		policyApi.POST("/translate", ipLimiter.Middleware(10.0/60, 3), s.handleTranslatePolicy())
		policyApi.DELETE("/:name", s.deletePolicy)
	}

	s.userRouter()

	s.workspaceRouter()

	s.relayRouter()

	s.memberRouter()

	s.invitationRouter()

	s.monitorRouter()

	s.alertRouter()

	s.customMetricRouter()

	s.profileRouter()

	s.dashboardRouter()

	s.auditRouter()

	s.workflowRouter()

	s.peeringRouter()

	s.aiRouter()

	s.intentRouter()

	s.snapshotRouter()

	s.agentRouter()

	s.agentIsolationRouter()
	s.mcpServerRouter()
	s.agentPolicyRouter()

	s.peerIdentityRouter()
	s.agentIdentityRouter()

	s.platformRouter()

	s.featureRouter()

	s.authRouter(s.authService)

	// Discovery — no auth required; returns NATS and WebSocket signaling URLs.
	api.GET("/discovery", s.handleDiscovery())

	// WebSocket signaling & relay endpoints (/ws/signal, /ws/relay) — 443/reverse-proxy friendly.
	s.GET("/ws/signal", s.handleSignalWS())
	s.GET("/ws/relay", s.handleRelayWS())

	// Public install script — served without authentication.
	s.GET("/install.sh", installScriptHandler())

	s.demoRouter()

	// SPA static resources: must be registered last, catch all unmatched paths via NoRoute
	s.logger.Info("Registering SPA static files")
	web.RegisterHandlers(s.Engine)

	return nil
}

func (s *Server) ListNetworks(c *gin.Context) {

}

func (s *Server) GetPeers(c *gin.Context) {}

func (s *Server) listTokens() gin.HandlerFunc {
	return func(c *gin.Context) {
		var pageParam dto.PageRequest
		err := c.ShouldBindQuery(&pageParam)
		if err != nil {
			resp.BadRequest(c, "invalid params")
			return
		}
		tokens, err := s.networkController.ListTokens(c.Request.Context(), &pageParam)
		if err != nil {
			resp.Error(c, err.Error())
			return
		}

		resp.OK(c, tokens)
	}
}

func (s *Server) generateToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		var req dto.TokenDto
		// Body is optional for backward compat (Dashboard may POST empty body)
		_ = c.ShouldBindJSON(&req)

		token, err := s.tokenController.Create(c.Request.Context(), &req)
		if err != nil {
			resp.Error(c, err.Error())
			return
		}

		resp.OK(c, map[string]interface{}{
			"token": token,
		})
	}
}

func (s *Server) rmToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := c.Param("token")
		if token == "" {
			resp.Error(c, "token is required")
			return
		}
		err := s.tokenController.Delete(c.Request.Context(), strings.ToLower(token))
		if err != nil {
			resp.Error(c, err.Error())
			return
		}

		resp.OK(c, nil)
	}
}

func CreateNetwork(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.BadRequest(c, "invalid json")
		return
	}

	resp.OK(c, gin.H{
		"message": "Network created successfully",
		"id":      req.Name,
	})
}

func (s *Server) listPeers(c *gin.Context) {
	var pageParam dto.PageRequest
	err := c.ShouldBindQuery(&pageParam)
	if err != nil {
		resp.BadRequest(c, "invalid params")
		return
	}

	data, err := s.peerController.ListPeers(c.Request.Context(), &pageParam)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}

	resp.OK(c, data)
}

func (s *Server) updatePeer(c *gin.Context) {
	var req dto.PeerDto
	err := c.ShouldBindJSON(&req)
	if err != nil {
		resp.BadRequest(c, "invalid params")
		return
	}

	vo, err := s.peerController.UpdatePeer(c.Request.Context(), &req)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}

	resp.OK(c, vo)
}

func (s *Server) peerNamespace(c *gin.Context) (string, error) {
	ctx := c.Request.Context()
	wsID, _ := ctx.Value(infra.WorkspaceKey).(string)
	ws, err := s.store.Workspaces().GetByID(ctx, wsID)
	if err != nil {
		return "", err
	}
	return ws.Namespace, nil
}

// resolveWorkspaceNamespace resolves a workspace ID to its K8s namespace name.
// nolint:unused
func (s *Server) resolveWorkspaceNamespace(ctx context.Context, wsID string) (string, error) {
	if wsID == "" {
		return "", fmt.Errorf("workspaceId is required")
	}
	ws, err := s.store.Workspaces().GetByID(ctx, wsID)
	if err != nil {
		return "", err
	}
	return ws.Namespace, nil
}

func (s *Server) disablePeer(c *gin.Context) {
	name := c.Param("name")
	ns, err := s.peerNamespace(c)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}
	if err := s.peerController.DisablePeer(c.Request.Context(), ns, name); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

// setPeerApproval transitions a peer between approved/revoked (ADR-0003).
// Admin-only: the route is tightened above the group's viewer-level auth.
func (s *Server) setPeerApproval(c *gin.Context) {
	name := c.Param("name")
	ns, err := s.peerNamespace(c)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		resp.Error(c, err.Error())
		return
	}
	if err := s.peerController.SetPeerApproval(c.Request.Context(), ns, name, body.Status); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

func (s *Server) enablePeer(c *gin.Context) {
	name := c.Param("name")
	ns, err := s.peerNamespace(c)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}
	if err := s.peerController.EnablePeer(c.Request.Context(), ns, name); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

func (s *Server) deletePeerHandler(c *gin.Context) {
	name := c.Param("name")
	ns, err := s.peerNamespace(c)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}
	if err := s.peerController.DeletePeer(c.Request.Context(), ns, name); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

func (s *Server) setAdvertisedRoutes(c *gin.Context) {
	name := c.Param("name")
	var req dto.AdvertisedRoutesDto
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.BadRequest(c, "invalid params")
		return
	}
	if err := s.peerController.SetAdvertisedRoutes(c.Request.Context(), name, req.Routes); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

func (s *Server) setRouteSelection(c *gin.Context) {
	consumerName := c.Param("name")
	var req dto.RouteSelectionDto
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.BadRequest(c, "invalid params")
		return
	}
	if err := s.peerController.SetRouteSelection(c.Request.Context(), consumerName, req.Provider, req.Selected); err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, nil)
}

func (s *Server) listRouteSelections(c *gin.Context) {
	consumerName := c.Param("name")
	names, err := s.peerController.ListRouteSelections(c.Request.Context(), consumerName)
	if err != nil {
		resp.Error(c, err.Error())
		return
	}
	resp.OK(c, names)
}

func (s *Server) handleDiscovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		natsURL := s.cfg.SignalingURL
		// Prefer DB-stored value (set via platform settings UI)
		if dbURL, err := s.store.SystemConfig().Get(c.Request.Context(), models.ConfigKeyNatsURL); err == nil && dbURL != "" {
			natsURL = dbURL
		}
		if natsURL == "" {
			natsURL = "nats://127.0.0.1:4222"
		}

		// STUN URL: prefer DB-stored value, then server config, then empty (agent uses its built-in default).
		stunURL := s.cfg.StunServerURL
		if dbStun, err := s.store.SystemConfig().Get(c.Request.Context(), models.ConfigKeyStunURL); err == nil && dbStun != "" {
			stunURL = dbStun
		}

		// Enforcer mode: server global default from config.
		enforcerMode := s.cfg.EnforcerMode
		if enforcerMode == "" {
			enforcerMode = "auto"
		}

		wsScheme := "ws"
		if c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
			wsScheme = "wss"
		}
		wsSignalURL := ""
		wsRelayURL := ""
		if c.Request.Host != "" {
			wsSignalURL = wsScheme + "://" + c.Request.Host + "/ws/signal"
			wsRelayURL = wsScheme + "://" + c.Request.Host + "/ws/relay"
		}

		resp.OK(c, gin.H{
			"nats_url":      natsURL,
			"ws_signal_url": wsSignalURL,
			"ws_relay_url":  wsRelayURL,
			"stun_url":      stunURL,
			"enforcer_mode": enforcerMode,
		})
	}
}

func (s *Server) handleRelayWS() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.wsRelay == nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		s.wsRelay.ServeHTTP(c.Writer, c.Request)
	}
}

func (s *Server) handleSignalWS() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.wsHub == nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		token := c.Query("token")
		if authHdr := c.GetHeader("Authorization"); strings.HasPrefix(authHdr, "Bearer ") {
			token = strings.TrimPrefix(authHdr, "Bearer ")
		}
		// If a JWT (3 dot-separated segments) is presented, validate it against
		// the server's JWT secret before upgrading the WebSocket.
		if token != "" && strings.Count(token, ".") == 2 {
			if _, err := serverutils.ParseToken(token); err != nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
				return
			}
		}
		s.wsHub.ServeHTTP(c.Writer, c.Request)
	}
}
