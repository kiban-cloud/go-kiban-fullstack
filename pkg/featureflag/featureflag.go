// Package featureflag es el cliente del servicio de feature flags de kiban
// (kiban-cloud/feature-flags). Cada instancia guarda en memoria el snapshot de
// los flags de su producto y lo refresca de forma perezosa: cuando alguien
// pregunta y la copia tiene más de un minuto. No hay goroutine de fondo.
//
//	ff := featureflag.New(featureflag.Config{
//	    URL:    cfg.FeatureFlagsURL,   // https://cloud.kiban.com/feature-flags
//	    APIKey: cfg.FeatureFlagsKey,   // de Secret Manager
//	    Local:  cfg.FeatureFlagsLocal, // "A,B": prende A y B para todos; solo fuera de Cloud Run
//	})
//	if ff.Enabled(ctx, "IFT_TIPO_LINEA", tenant.ID) { … }
//
// Ante la duda, apagado: un flag que no existe, con estado desconocido o sin
// snapshot cargado está apagado.
package featureflag

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	DefaultTTL     = time.Minute
	DefaultTimeout = 2 * time.Second

	stateOn        = "on"
	stateCompanies = "companies"
)

// Flags es lo que usan los productos. Client y Fijo lo implementan.
type Flags interface {
	// Enabled dice si el flag está prendido para el cliente (companyId en
	// kiban cloud, id del tenant en los demás productos).
	Enabled(ctx context.Context, key, cliente string) bool
	// EnabledFor devuelve, ordenadas, las claves prendidas para el cliente.
	EnabledFor(ctx context.Context, cliente string) []string
}

type Config struct {
	// URL base del servicio, sin /v1: https://cloud.kiban.com/feature-flags.
	URL string
	// APIKey es la llave de lector del producto y ambiente.
	APIKey string
	// Local son claves separadas por coma que se prenden para todos sin
	// llamar al servicio. Solo vale fuera de Cloud Run (sin K_REVISION).
	Local string
	// TTL de la copia en memoria. Default 1 min.
	TTL time.Duration
	// Timeout de cada petición al servicio. Default 2 s.
	Timeout time.Duration
	// HTTPClient opcional.
	HTTPClient *http.Client
}

type flag struct {
	state    string
	clientes map[string]struct{}
}

func (f flag) enabled(cliente string) bool {
	switch f.state {
	case stateOn:
		return true
	case stateCompanies:
		_, ok := f.clientes[cliente]
		return ok
	}
	return false
}

type Client struct {
	cfg  Config
	http *http.Client
	now  func() time.Time

	mu        sync.RWMutex
	flags     map[string]flag // nil mientras no haya cargado nunca
	etag      string
	checkedAt time.Time // último intento, haya salido bien o no

	load       singleflight.Group
	refreshing atomic.Bool
}

// New arma el cliente. Fuera de Cloud Run, con Local o sin URL, no llama al
// servicio: solo las claves de Local están prendidas.
func New(cfg Config) Flags {
	enCloudRun := os.Getenv("K_REVISION") != ""
	if !enCloudRun && (cfg.Local != "" || cfg.URL == "") {
		return NewLocal(cfg.Local)
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	return &Client{cfg: cfg, http: httpClient, now: time.Now}
}

func (c *Client) Enabled(ctx context.Context, key, cliente string) bool {
	f, ok := c.snapshot(ctx)[key]
	return ok && f.enabled(cliente)
}

func (c *Client) EnabledFor(ctx context.Context, cliente string) []string {
	return enabledFor(c.snapshot(ctx), cliente)
}

// snapshot devuelve la copia vigente y, si ya venció, la refresca:
//   - con copia: refresca solo un request a la vez; los demás siguen con la
//     copia anterior sin esperar.
//   - sin copia: todos esperan la misma carga (hasta Timeout). Si falla, quedan
//     apagados y no se reintenta hasta que pase el TTL.
func (c *Client) snapshot(ctx context.Context) map[string]flag {
	c.mu.RLock()
	flags, checkedAt := c.flags, c.checkedAt
	c.mu.RUnlock()

	if !checkedAt.IsZero() && c.now().Sub(checkedAt) < c.cfg.TTL {
		return flags
	}
	if flags != nil {
		if c.refreshing.CompareAndSwap(false, true) {
			c.refresh(ctx)
			c.refreshing.Store(false)
		}
	} else {
		_, _, _ = c.load.Do("load", func() (any, error) {
			c.refresh(ctx)
			return nil, nil
		})
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.flags
}

type snapshotBody struct {
	Flags []struct {
		Key      string   `json:"key"`
		State    string   `json:"state"`
		Clientes []string `json:"clientes"`
	} `json:"flags"`
}

func (c *Client) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.Timeout)
	defer cancel()

	c.mu.RLock()
	etag := c.etag
	c.mu.RUnlock()

	flags, nuevoEtag, err := c.fetch(ctx, etag)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkedAt = c.now()
	if err != nil {
		slog.WarnContext(ctx, "featureflag: no se pudo refrescar el snapshot; se queda la copia anterior",
			"error", err.Error(), "conCopia", c.flags != nil)
		return
	}
	if flags != nil {
		c.flags, c.etag = flags, nuevoEtag
	}
}

// fetch devuelve flags nil si el servicio respondió 304.
func (c *Client) fetch(ctx context.Context, etag string) (map[string]flag, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL+"/v1/snapshot", nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("x-api-key", c.cfg.APIKey)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotModified:
		return nil, etag, nil
	case http.StatusOK:
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return nil, "", fmt.Errorf("el servicio respondió %d", res.StatusCode)
	}

	var body snapshotBody
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, "", fmt.Errorf("snapshot ilegible: %w", err)
	}
	flags := make(map[string]flag, len(body.Flags))
	for _, f := range body.Flags {
		clientes := make(map[string]struct{}, len(f.Clientes))
		for _, id := range f.Clientes {
			clientes[id] = struct{}{}
		}
		flags[f.Key] = flag{state: f.State, clientes: clientes}
	}
	return flags, res.Header.Get("ETag"), nil
}

func enabledFor(flags map[string]flag, cliente string) []string {
	out := []string{}
	for key, f := range flags {
		if f.enabled(cliente) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// estatico sirve para Local y Fijo: flags que no cambian.
type estatico map[string]flag

func (e estatico) Enabled(_ context.Context, key, cliente string) bool {
	f, ok := e[key]
	return ok && f.enabled(cliente)
}

func (e estatico) EnabledFor(_ context.Context, cliente string) []string {
	return enabledFor(e, cliente)
}

// NewLocal prende para todos las claves de una lista separada por comas.
func NewLocal(claves string) Flags {
	e := estatico{}
	for _, k := range strings.Split(claves, ",") {
		if k = strings.TrimSpace(k); k != "" {
			e[k] = flag{state: stateOn}
		}
	}
	return e
}

// Fijo es para pruebas: cada clave con lista nil está prendida para todos; con
// lista, solo para esos clientes.
//
//	featureflag.Fijo(map[string][]string{"A": nil, "B": {"2068"}})
func Fijo(flags map[string][]string) Flags {
	e := estatico{}
	for k, clientes := range flags {
		if clientes == nil {
			e[k] = flag{state: stateOn}
			continue
		}
		set := make(map[string]struct{}, len(clientes))
		for _, id := range clientes {
			set[id] = struct{}{}
		}
		e[k] = flag{state: stateCompanies, clientes: set}
	}
	return e
}
