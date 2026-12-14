package health

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
)

func TestParseTCP(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port int
	}{
		{"5432", "127.0.0.1", 5432},
		{":8080", "127.0.0.1", 8080},
		{"localhost:3000", "localhost", 3000},
		{"[::1]:8080", "::1", 8080},
	}
	for _, tc := range cases {
		h, p := parseTCP(tc.in)
		if h != tc.host || p != tc.port {
			t.Errorf("parseTCP(%q) = (%q, %d), want (%q, %d)", tc.in, h, p, tc.host, tc.port)
		}
	}
}

func TestCheckHTTPAndTCP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	svc := &config.ServiceConfig{Name: "api", Cwd: t.TempDir()}
	if res := Check(&config.HealthCheck{Http: srv.URL + "/ok", Timeout: 2000}, svc, ""); !res.OK {
		t.Fatalf("http 200 = %+v", res)
	}
	if res := Check(&config.HealthCheck{Http: srv.URL + "/fail", Timeout: 2000}, svc, ""); res.OK {
		t.Fatalf("http 503 = %+v", res)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if res := Check(&config.HealthCheck{Tcp: "127.0.0.1:" + strconv.Itoa(port), Timeout: 1000}, svc, ""); !res.OK {
		t.Fatalf("tcp open = %+v", res)
	}
	l.Close()
	if res := Check(&config.HealthCheck{Tcp: "127.0.0.1:" + strconv.Itoa(port), Timeout: 200}, svc, ""); res.OK {
		t.Fatalf("tcp closed = %+v", res)
	}
}

func TestCheckCmdReceivesMergedEnv(t *testing.T) {
	if platform.IsWindows {
		t.Skip("POSIX shell test")
	}
	svc := &config.ServiceConfig{Name: "api", Cwd: t.TempDir(), Env: map[string]string{}}
	env := map[string]string{"FROM_ENV_FILE": "secret-ok"}
	res := CheckContext(context.Background(), &config.HealthCheck{Cmd: `test "$FROM_ENV_FILE" = "secret-ok"`, Timeout: 2000}, svc, env, "")
	if !res.OK {
		t.Fatalf("cmd check with env_file var failed: %+v", res)
	}
}
