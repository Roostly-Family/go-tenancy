package routers_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/labstack/echo/v4"

	"github.com/Roostly-Family/go-tenancy"
)

func tenantEcho(w http.ResponseWriter, r *http.Request) {
	id, err := tenancy.FromContext(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, id)
}

func TestGinWrapH(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	mw := tenancy.Middleware(tenancy.Header("X-Tenant-ID"))
	r.GET("/tasks", gin.WrapH(mw(http.HandlerFunc(tenantEcho))))

	req := httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.Header.Set("X-Tenant-ID", "acme")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "acme" || rec.Header().Get("Vary") != "X-Tenant-ID" {
		t.Fatalf("gin: code=%d body=%q vary=%q", rec.Code, rec.Body.String(), rec.Header().Get("Vary"))
	}
}

func TestEchoWrapMiddleware(t *testing.T) {
	e := echo.New()
	e.Use(echo.WrapMiddleware(tenancy.Middleware(tenancy.Header("X-Tenant-ID"))))
	e.GET("/tasks", func(c echo.Context) error {
		id, err := tenancy.FromContext(c.Request().Context())
		if err != nil {
			return err
		}
		return c.String(http.StatusOK, string(id))
	})

	req := httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.Header.Set("X-Tenant-ID", "acme")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "acme" || rec.Header().Get("Vary") != "X-Tenant-ID" {
		t.Fatalf("echo: code=%d body=%q vary=%q", rec.Code, rec.Body.String(), rec.Header().Get("Vary"))
	}
}

func TestFiberAdaptorHTTPHandler(t *testing.T) {
	app := fiber.New()
	mw := tenancy.Middleware(tenancy.Header("X-Tenant-ID"))
	app.Get("/tasks", adaptor.HTTPHandler(mw(http.HandlerFunc(tenantEcho))))

	req := httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.Header.Set("X-Tenant-ID", "acme")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("fiber app.Test: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "acme" || resp.Header.Get("Vary") != "X-Tenant-ID" {
		t.Fatalf("fiber: code=%d body=%q vary=%q", resp.StatusCode, string(body), resp.Header.Get("Vary"))
	}
}
