package api

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGroupBadgeRequestReadCompatibility(t *testing.T) {
	for _, tc := range []struct {
		device, query string
		mark          bool
	}{
		{"mobile", "", false},
		{"mobile", "?peek=1", false},
		{"mobile", "?peek=0", true},
		{"desktop", "", true},
		{"desktop", "?peek=1", false},
		{"desktop", "?peek=0", true},
		{"desktop", "?peek=invalid", false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/apply/list/group"+tc.query, nil)
		c.Request.Header.Set("device", tc.device)
		if markGroupRequestsRead(c) != tc.mark {
			t.Errorf("unexpected read mode for %+v", tc)
		}
	}
}
