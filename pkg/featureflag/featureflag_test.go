package featureflag

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type servidor struct {
	*httptest.Server
	llamadas atomic.Int32
	mu       sync.Mutex
	status   int
	body     string
	etag     string
	espera   time.Duration
	llave    string
}

func nuevoServidor(t *testing.T) *servidor {
	s := &servidor{status: http.StatusOK, etag: `"v1"`,
		body: `{"flags":[{"key":"ON","state":"on","clientes":[]},{"key":"ALGUNOS","state":"companies","clientes":["2068"]},{"key":"OFF","state":"off","clientes":[]},{"key":"RARO","state":"quizas","clientes":[]}]}`}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.llamadas.Add(1)
		s.mu.Lock()
		status, body, etag, espera := s.status, s.body, s.etag, s.espera
		s.llave = r.Header.Get("x-api-key")
		s.mu.Unlock()
		time.Sleep(espera)
		if r.URL.Path != "/feature-flags/v1/snapshot" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if status == http.StatusOK && r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *servidor) set(f func(s *servidor)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

type reloj struct {
	mu sync.Mutex
	t  time.Time
}

func (r *reloj) now() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.t }
func (r *reloj) avanza(d time.Duration) { r.mu.Lock(); r.t = r.t.Add(d); r.mu.Unlock() }

func cliente(t *testing.T, s *servidor, timeout time.Duration) (*Client, *reloj) {
	t.Setenv("K_REVISION", "feature-flags-00001")
	r := &reloj{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	c := New(Config{URL: s.URL + "/feature-flags/", APIKey: "ffk_x", Timeout: timeout}).(*Client)
	c.now = r.now
	return c, r
}

func TestClient(t *testing.T) {
	ctx := context.Background()

	t.Run("evalúa por estado y cliente", func(t *testing.T) {
		s := nuevoServidor(t)
		c, _ := cliente(t, s, time.Second)

		assert.True(t, c.Enabled(ctx, "ON", "1"))
		assert.True(t, c.Enabled(ctx, "ALGUNOS", "2068"))
		assert.False(t, c.Enabled(ctx, "ALGUNOS", "1"))
		assert.False(t, c.Enabled(ctx, "OFF", "2068"))
		assert.False(t, c.Enabled(ctx, "RARO", "2068"), "estado desconocido = apagado")
		assert.False(t, c.Enabled(ctx, "NO_EXISTE", "2068"))
		assert.Equal(t, []string{"ALGUNOS", "ON"}, c.EnabledFor(ctx, "2068"))
		assert.Equal(t, int32(1), s.llamadas.Load(), "una sola llamada mientras la copia está fresca")
		assert.Equal(t, "ffk_x", s.llave)
	})

	t.Run("al vencer pregunta con If-None-Match y un 304 conserva la copia", func(t *testing.T) {
		s := nuevoServidor(t)
		c, r := cliente(t, s, time.Second)
		require.True(t, c.Enabled(ctx, "ON", "1"))

		r.avanza(61 * time.Second)
		assert.True(t, c.Enabled(ctx, "ON", "1"))
		assert.Equal(t, int32(2), s.llamadas.Load())

		s.set(func(s *servidor) { s.etag, s.body = `"v2"`, `{"flags":[{"key":"ON","state":"off","clientes":[]}]}` })
		r.avanza(61 * time.Second)
		assert.False(t, c.Enabled(ctx, "ON", "1"), "el cambio llega en el siguiente refresco")
	})

	t.Run("si el servicio falla se queda la copia anterior", func(t *testing.T) {
		s := nuevoServidor(t)
		c, r := cliente(t, s, time.Second)
		require.True(t, c.Enabled(ctx, "ON", "1"))

		s.set(func(s *servidor) { s.status = http.StatusInternalServerError })
		r.avanza(61 * time.Second)
		assert.True(t, c.Enabled(ctx, "ON", "1"))
		assert.True(t, c.Enabled(ctx, "ON", "1"))
		assert.Equal(t, int32(2), s.llamadas.Load(), "no reintenta antes del TTL")
	})

	t.Run("sin copia y con el servicio caído todo está apagado", func(t *testing.T) {
		s := nuevoServidor(t)
		s.set(func(s *servidor) { s.status = http.StatusUnauthorized })
		c, r := cliente(t, s, time.Second)

		assert.False(t, c.Enabled(ctx, "ON", "1"))
		assert.Empty(t, c.EnabledFor(ctx, "1"))
		assert.Equal(t, int32(1), s.llamadas.Load(), "no reintenta antes del TTL")

		s.set(func(s *servidor) { s.status = http.StatusOK })
		r.avanza(61 * time.Second)
		assert.True(t, c.Enabled(ctx, "ON", "1"))
	})

	t.Run("timeout: no espera más de lo configurado", func(t *testing.T) {
		s := nuevoServidor(t)
		s.set(func(s *servidor) { s.espera = 300 * time.Millisecond })
		c, _ := cliente(t, s, 50*time.Millisecond)

		inicio := time.Now()
		assert.False(t, c.Enabled(ctx, "ON", "1"))
		assert.Less(t, time.Since(inicio), 250*time.Millisecond)
	})

	t.Run("la primera carga es una sola aunque lleguen muchos requests", func(t *testing.T) {
		s := nuevoServidor(t)
		s.set(func(s *servidor) { s.espera = 100 * time.Millisecond })
		c, _ := cliente(t, s, time.Second)

		var wg sync.WaitGroup
		var prendidos atomic.Int32
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c.Enabled(ctx, "ON", "1") {
					prendidos.Add(1)
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, int32(1), s.llamadas.Load())
		assert.Equal(t, int32(20), prendidos.Load())
	})

	t.Run("con copia vencida solo un request refresca y los demás no esperan", func(t *testing.T) {
		s := nuevoServidor(t)
		c, r := cliente(t, s, time.Second)
		require.True(t, c.Enabled(ctx, "ON", "1"))
		s.set(func(s *servidor) { s.espera = 200 * time.Millisecond })
		r.avanza(61 * time.Second)

		go c.Enabled(ctx, "ON", "1")
		time.Sleep(50 * time.Millisecond)
		inicio := time.Now()
		assert.True(t, c.Enabled(ctx, "ON", "1"))
		assert.Less(t, time.Since(inicio), 100*time.Millisecond)
		time.Sleep(250 * time.Millisecond)
		assert.Equal(t, int32(2), s.llamadas.Load())
	})
}

func TestNew(t *testing.T) {
	ctx := context.Background()

	t.Run("fuera de Cloud Run con Local no llama al servicio", func(t *testing.T) {
		t.Setenv("K_REVISION", "")
		s := nuevoServidor(t)
		ff := New(Config{URL: s.URL, APIKey: "x", Local: " A , B "})
		assert.True(t, ff.Enabled(ctx, "A", "cualquiera"))
		assert.True(t, ff.Enabled(ctx, "B", ""))
		assert.False(t, ff.Enabled(ctx, "ON", "1"))
		assert.Equal(t, int32(0), s.llamadas.Load())
	})

	t.Run("fuera de Cloud Run sin URL todo apagado", func(t *testing.T) {
		t.Setenv("K_REVISION", "")
		assert.Empty(t, New(Config{}).EnabledFor(ctx, "1"))
	})

	t.Run("en Cloud Run se ignora Local", func(t *testing.T) {
		t.Setenv("K_REVISION", "rev-1")
		s := nuevoServidor(t)
		ff := New(Config{URL: s.URL + "/feature-flags", APIKey: "x", Local: "A"})
		assert.False(t, ff.Enabled(ctx, "A", "1"))
		assert.True(t, ff.Enabled(ctx, "ON", "1"))
	})
}

func TestFijo(t *testing.T) {
	ff := Fijo(map[string][]string{"TODOS": nil, "ALGUNOS": {"2068"}})
	ctx := context.Background()
	assert.True(t, ff.Enabled(ctx, "TODOS", "1"))
	assert.True(t, ff.Enabled(ctx, "ALGUNOS", "2068"))
	assert.False(t, ff.Enabled(ctx, "ALGUNOS", "1"))
	assert.Equal(t, []string{"ALGUNOS", "TODOS"}, ff.EnabledFor(ctx, "2068"))
}
