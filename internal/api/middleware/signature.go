package middleware

import (
	"bytes"
	"crypto/ed25519"

	"encoding/base64"
	"fmt"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
)

type responseBodyWriter struct {
	gin.ResponseWriter
	body    *bytes.Buffer
	written bool
}

func (r *responseBodyWriter) WriteHeader(code int) {
	if !r.written {
		r.ResponseWriter.WriteHeader(code)
	}
}

func (r *responseBodyWriter) WriteHeaderNow() { r.written = true }

func (r *responseBodyWriter) Write(b []byte) (int, error) {
	r.WriteHeaderNow()
	return r.body.Write(b)
}

func (r *responseBodyWriter) WriteString(s string) (int, error) {
	r.WriteHeaderNow()
	return r.body.WriteString(s)
}

func (r *responseBodyWriter) Written() bool { return r.written }

func (r *responseBodyWriter) Size() int {
	if !r.written {
		return -1
	}
	return r.body.Len()
}

// Signed responses must stay buffered until their final body is known.
func (r *responseBodyWriter) Flush() { r.WriteHeaderNow() }

func ResponseSigningMiddleware(privateKeyBase64 string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if privateKeyBase64 == "" {
			c.Next()
			return
		}

		// Decode private key
		privateKeyBytes, err := base64.StdEncoding.DecodeString(privateKeyBase64)
		if err != nil {

			slog.Error("Invalid response signing key", "error", err)
			c.Next()
			return
		}

		if len(privateKeyBytes) != ed25519.PrivateKeySize {
			slog.Error("Invalid response signing key size", "size", len(privateKeyBytes), "expected", ed25519.PrivateKeySize)
			c.Next()
			return
		}

		privateKey := ed25519.PrivateKey(privateKeyBytes)

		w := &responseBodyWriter{body: &bytes.Buffer{}, ResponseWriter: c.Writer}
		c.Writer = w

		c.Next()

		timestamp := time.Now().UTC().Format(time.RFC3339)
		body := w.body.Bytes()

		// Signature payload: timestamp + body
		// Prevents replay of body with old timestamp
		payload := fmt.Sprintf("%s.%s", timestamp, string(body))

		signature := ed25519.Sign(privateKey, []byte(payload))
		signatureBase64 := base64.StdEncoding.EncodeToString(signature)

		c.Header("X-Clortho-Signature", signatureBase64)
		c.Header("X-Clortho-Timestamp", timestamp)

		// Commit headers only after the signature is ready. Writing through
		// the underlying writer earlier drops these headers on real HTTP
		// connections, even though a recorder's live Header map shows them.
		c.Writer = w.ResponseWriter
		if _, err := c.Writer.Write(body); err != nil {
			slog.Error("Failed to write signed response", "error", err)
		}
	}
}
