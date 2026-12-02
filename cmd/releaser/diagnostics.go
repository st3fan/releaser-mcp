package main

import (
	"encoding/base64"
	"errors"
	"log"
	"os/exec"
	"regexp"
	"strings"
)

// Keep CLI stderr bounded even if a daemon emits a large progress stream.
type stderrTail []byte

func (b *stderrTail) Write(p []byte) (int, error) {
	const limit = 8192
	n := len(p)
	if n >= limit {
		*b = append((*b)[:0], p[n-limit:]...)
	} else {
		if excess := len(*b) + n - limit; excess > 0 {
			*b = (*b)[excess:]
		}
		*b = append(*b, p...)
	}
	return n, nil
}

var diagnosticURL = regexp.MustCompile(`(?i)(https?://)([^/@\s]+@)?([^?\s'"]+)(\?[^\s'"]*)?`)
var diagnosticAuth = regexp.MustCompile(`(?i)\b(basic|bearer)\s+[a-z0-9._~+/=-]+`)

func logRemoteError(operation, target string, err error, secrets ...string) {
	detail := err.Error()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		detail += ": " + strings.TrimSpace(string(exit.Stderr))
	}
	clean := func(s string) string {
		for _, value := range secrets {
			if value != "" {
				s = strings.ReplaceAll(s, value, "[redacted]")
			}
		}
		s = diagnosticURL.ReplaceAllString(s, "${1}${3}")
		s = diagnosticAuth.ReplaceAllString(s, "[redacted]")
		if len(s) > 4096 {
			s = s[:4096] + "..."
		}
		return s
	}
	log.Printf("remote operation=%q target=%q error=%q", operation, clean(target), clean(detail))
}

func basicCredential(user, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}
