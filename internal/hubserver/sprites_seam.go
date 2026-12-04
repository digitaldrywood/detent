package hubserver

import (
	"context"
	"net/http"

	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
)

var errSpriteNameTaken = sprites.ErrNameTaken
var errSpriteNamesExhausted = sprites.ErrNamesExhausted
var errSpritesTokenRejected = sprites.ErrTokenRejected
var errSpritesBilling = sprites.ErrBilling

const spriteSandboxUnavailableReason = sprites.SandboxUnavailableReason

type spritePoolSettings = sprites.PoolSettings
type spriteScaleInput = sprites.ScaleInput

func validSpritesSlug(slug string) bool { return sprites.ValidSlug(slug) }
func validateSpritesToken(ctx context.Context, client *http.Client, token []byte) (string, []byte, func(context.Context), error) {
	return sprites.ResolveToken(ctx, client, token)
}

type spriteNameGenerator struct {
	intN      func(int) int
	generator *sprites.NameGenerator
}
