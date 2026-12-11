package tenant

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/entryauthority"
)

type TenantSpec struct {
	Organization    Organization
	Directory       string
	Socket          string
	PublicURL       string
	Issuer          string
	PublicKey       string
	RequestBudget   time.Duration
	Check           func(context.Context) error
	ResolveKey      entryauthority.Resolver
	ArchiveContents attachment.ArchiveContentStore
	Content         entryauthority.ContentHandler
	RunDetails      attachment.DetailStore
	Icons           attachment.IconStore
	ReadArchive     entryauthority.ArchiveReader
}

type Launcher interface {
	Start(context.Context, TenantSpec) error
	WaitReady(context.Context, string) error
	Stop(string) error
	Close() error
	Failure(string) error
}
