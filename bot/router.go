package bot

import (
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
)

var allowedPrefixes []netip.Prefix
var cidrOnce sync.Once

func InitRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.Use(cors.Default())
	r.POST("/github/webhook", ipWhitelistMiddleware(), GithubHandler)
	return r
}
func ipWhitelistMiddleware() gin.HandlerFunc {
	cidrOnce.Do(func() {
		allowedPrefixes = nil
		if C.Security.AllowedIPs == "" {
			return
		}
		for _, s := range strings.Split(C.Security.AllowedIPs, ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			if !strings.Contains(s, "/") {
				s += pick(net.ParseIP(s).To4() != nil, "/32", "/128")
			}
			_, cidr, err := net.ParseCIDR(s)
			if err != nil {
				slog.Error("Invalid CIDR in GITHUB_WEBHOOK_IPS, skipping", "cidr", s, "error", err)
				continue
			}
			allowedPrefixes = append(allowedPrefixes, netip.MustParsePrefix(cidr.String()))
		}
		if len(allowedPrefixes) == 0 {
			slog.Warn("GITHUB_WEBHOOK_IPS is set but no valid CIDRs parsed, all requests will be rejected")
		}
	})
	return func(c *gin.Context) {
		if len(allowedPrefixes) == 0 && C.Security.AllowedIPs == "" {
			c.Next()
			return
		}
		ipStr := extractClientIP(c)
		ip, err := netip.ParseAddr(ipStr)
		if ipStr == "" {
			slog.Warn("Unable to determine client IP, rejecting request")
			c.AbortWithStatusJSON(403, gin.H{"code": 403, "msg": "forbidden: unable to determine client IP"})
			return
		}
		if err != nil || ip.Zone() != "" {
			slog.Warn("Invalid client IP, rejecting", "ip", ipStr)
			c.AbortWithStatusJSON(403, gin.H{"code": 403, "msg": "forbidden"})
			return
		}
		for _, p := range allowedPrefixes {
			if p.Contains(ip) || (ip.Is4In6() && p.Contains(ip.Unmap())) {
				c.Next()
				return
			}
		}
		slog.Warn("Webhook request rejected by IP whitelist", "ip", ipStr)
		c.AbortWithStatusJSON(403, gin.H{"code": 403, "msg": "forbidden: ip not allowed"})
	}
}
func extractClientIP(c *gin.Context) string {
	xff, _, _ := strings.Cut(c.GetHeader("X-Forwarded-For"), ",")
	if ip := strings.TrimSpace(xff); ip != "" {
		return ip
	}
	if xri := c.GetHeader("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	if host, _, err := net.SplitHostPort(c.Request.RemoteAddr); err == nil {
		return host
	}
	return c.Request.RemoteAddr
}
