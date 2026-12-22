package app

import (
	"fmt"
	"testing"

	"github.com/crosslink/internal/handler"
	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type guardExceedFake struct{ got service.GuardExceedHook }

func (f *guardExceedFake) SetGuardExceed(fn service.GuardExceedHook) { f.got = fn }

// The handlers FullSetup hands to the installer take the hook: checked by
// the compiler, not by remembering.
var (
	_ guardExceedTarget = (*service.GatewayService)(nil)
	_ guardExceedTarget = (*handler.OpenAIHandler)(nil)
	_ guardExceedTarget = (*handler.VideoHandler)(nil)
	_ guardExceedTarget = (*handler.ResponsesHandler)(nil)
)

// One installer, every endpoint that keeps the caps: the overlay hands the
// hook over once instead of reaching into each handler, which is how chat and
// messages came to be left out.
func TestGuardExceedInstaller_HandsTheHookToEveryTarget(t *testing.T) {
	targets := map[string]*guardExceedFake{
		"chat": {}, "messages": {}, "video": {}, "responses": {},
	}
	hook := func(orgID int64, providerName, model, dim string) {}

	guardExceedInstaller(targets["messages"], targets["chat"], targets["video"], targets["responses"])(hook)

	for name, f := range targets {
		require.NotNil(t, f.got, name)
		// Functions compare by identity only.
		assert.Equal(t, fmt.Sprintf("%p", hook), fmt.Sprintf("%p", f.got), "%s got this very hook", name)
	}
}
