package registry

import (
	"context"
	"sync/atomic"
)

var modelsListedHook atomic.Pointer[func(context.Context)]

// OnModelsListed sets the function that runs before every model listing, so a
// provider can bring its list up to date when a client actually asks for it.
func OnModelsListed(hook func(context.Context)) {
	modelsListedHook.Store(&hook)
}

func NotifyModelsListed(ctx context.Context) {
	if hook := modelsListedHook.Load(); hook != nil && *hook != nil {
		(*hook)(ctx)
	}
}
