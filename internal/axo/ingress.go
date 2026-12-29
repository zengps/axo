package axo

import (
	"github.com/looplj/axonhub/internal/contexts"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/ingress/omp"
)

// IngressMiddleware selects the explicit per-API-key OMP compatibility profile.
// It runs after host API-key authentication, so ordinary clients are untouched.
func IngressMiddleware() gin.HandlerFunc {
	salt, err := OMPSalt()
	var compatibility gin.HandlerFunc
	if err == nil {
		compatibility = omp.Middleware(omp.Options{Salt: salt, AnyKeys: AnyKeys})
	}
	return func(c *gin.Context) {
		key, ok := contexts.GetAPIKey(c.Request.Context())
		if !ok || ClientProfile(key.ID) != "omp" {
			c.Next()
			return
		}
		if compatibility == nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
				"type": "configuration_error", "message": "omp compatibility is not initialized",
			}})
			return
		}
		c.Set("client_profile", "omp")
		compatibility(c)
	}
}
