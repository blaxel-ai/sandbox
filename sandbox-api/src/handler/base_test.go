package handler

import (
	stdjson "encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestHandleWelcome(t *testing.T) {
	cases := []struct{ workspace, product, documentation string }{
		{"", "Blaxel", "https://docs.blaxel.ai/Sandboxes/Overview"},
		{"acme", "Blaxel", "https://docs.blaxel.ai/Sandboxes/Overview"},
		{"baseten-q84x4yw", "Baseten", "https://docs.baseten.co/sandboxes/overview"},
	}
	for _, c := range cases {
		t.Run(c.workspace, func(t *testing.T) {
			t.Setenv("BL_WORKSPACE", c.workspace)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			NewBaseHandler().HandleWelcome(ctx)

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
			}
			var body map[string]string
			if err := stdjson.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"apiReference":  "/swagger/doc.json",
				"message":       "Welcome to your " + c.product + " Sandbox. Discover your capabilities here: /swagger/doc.json",
				"documentation": c.documentation,
				"description":   "This sandbox provides a full-featured environment for running code securely. Visit the documentation to learn how to manage processes, access the filesystem, and more.",
			}
			for key, value := range want {
				if body[key] != value {
					t.Errorf("%s = %q, want %q", key, body[key], value)
				}
			}
		})
	}
}
