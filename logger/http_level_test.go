package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// capturarNivel corre LogHttpInfo contra un handler JSON propio y devuelve
// la severidad con la que salió la línea.
func capturarNivel(t *testing.T, info RequestInfo) string {
	t.Helper()

	var buf bytes.Buffer
	anterior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(anterior) })

	LogHttpInfo(context.Background(), info, false)

	linea := strings.TrimSpace(buf.String())
	if linea == "" {
		t.Fatal("no se emitió ninguna línea de log")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.Split(linea, "\n")[0]), &m); err != nil {
		t.Fatalf("la línea no es JSON: %v (%q)", err, linea)
	}
	nivel, _ := m["level"].(string)
	return nivel
}

func TestLogHttpInfo_NivelSegunStatus(t *testing.T) {
	err := errors.New("forbidden: demasiados códigos pedidos")

	// El caso que motivó el cambio: en datos-non-stop, los 194 cortes de
	// los topes de SMS de un intento de abuso entraron como ERROR, junto a
	// los 47 errores 500 que sí eran nuestros.
	t.Run("4xx con error es WARN, no ERROR", func(t *testing.T) {
		got := capturarNivel(t, RequestInfo{StatusCode: 403, Error: err})

		if got != "WARN" {
			t.Errorf("nivel = %q, se esperaba WARN: un 403 es culpa de lo que llegó, no nuestra", got)
		}
	})

	t.Run("401 con error tambien es WARN", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 401, Error: err}); got != "WARN" {
			t.Errorf("nivel = %q, se esperaba WARN", got)
		}
	})

	// Lo que sí es nuestro sigue en ERROR.
	t.Run("5xx con error sigue siendo ERROR", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 500, Error: err}); got != "ERROR" {
			t.Errorf("nivel = %q, se esperaba ERROR", got)
		}
	})

	// El caso de TagError: una degradación parcial que igual respondió 200.
	// Ahí el error es justo lo que nadie vería de otro modo, así que se
	// queda en ERROR a propósito.
	t.Run("error taggeado con 200 sigue siendo ERROR", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 200, Error: err}); got != "ERROR" {
			t.Errorf("nivel = %q, se esperaba ERROR: un 200 con error es una degradación silenciosa", got)
		}
	})

	// Sin error etiquetado, el comportamiento de siempre.
	t.Run("4xx sin error sigue en WARN", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 404}); got != "WARN" {
			t.Errorf("nivel = %q, se esperaba WARN", got)
		}
	})

	t.Run("5xx sin error sigue en ERROR", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 503}); got != "ERROR" {
			t.Errorf("nivel = %q, se esperaba ERROR", got)
		}
	})

	t.Run("2xx sin error sigue en INFO", func(t *testing.T) {
		if got := capturarNivel(t, RequestInfo{StatusCode: 200}); got != "INFO" {
			t.Errorf("nivel = %q, se esperaba INFO", got)
		}
	})
}
