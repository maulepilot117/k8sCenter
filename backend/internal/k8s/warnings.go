package k8s

import (
	"context"
	"sync"

	"k8s.io/client-go/rest"
)

// WarningCollector gathers the API server's Warning headers (deprecated
// APIs or fields, such as Service spec.externalIPs since Kubernetes 1.36)
// for one operation, so a caller can show them to the user.
type WarningCollector struct {
	mu   sync.Mutex
	seen map[string]bool
	list []string
}

type warningCollectorKey struct{}

// WithWarningCollector returns a context whose API requests record their
// warnings in the returned collector instead of the log.
func WithWarningCollector(ctx context.Context) (context.Context, *WarningCollector) {
	c := &WarningCollector{seen: map[string]bool{}}
	return context.WithValue(ctx, warningCollectorKey{}, c), c
}

// Warnings returns the distinct warnings in the order they arrived, or nil.
func (c *WarningCollector) Warnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.list) == 0 {
		return nil
	}
	return append([]string(nil), c.list...)
}

func (c *WarningCollector) add(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.seen[text] {
		c.seen[text] = true
		c.list = append(c.list, text)
	}
}

// collectingWarningHandler sends a warning to the request context's
// collector when there is one, and to client-go's logger otherwise.
type collectingWarningHandler struct {
	fallback rest.WarningHandlerWithContext
}

func (h collectingWarningHandler) HandleWarningHeaderWithContext(ctx context.Context, code int, agent, text string) {
	// 299 is the only code Kubernetes sends; anything else is not a
	// deprecation notice meant for the user.
	if c, ok := ctx.Value(warningCollectorKey{}).(*WarningCollector); ok && code == 299 && text != "" {
		c.add(text)
		return
	}
	h.fallback.HandleWarningHeaderWithContext(ctx, code, agent, text)
}

// InstallWarningHandler makes every client-go client without its own
// warning handler honor WithWarningCollector. Call it once at startup.
func InstallWarningHandler() {
	rest.SetDefaultWarningHandlerWithContext(collectingWarningHandler{fallback: rest.WarningLogger{}})
}
