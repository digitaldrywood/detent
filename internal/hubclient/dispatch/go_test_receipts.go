package dispatch

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/hubclient/api/validationclient"
)

type schedulerGoTestReceipts struct {
	scheduler *Scheduler
	project   string
}

func (s *Scheduler) GoTestReceipts(project string) gotestreceipt.Store {
	return schedulerGoTestReceipts{scheduler: s, project: project}
}

func (s schedulerGoTestReceipts) native() (*NativeClient, error) {
	connector := s.scheduler.nativeProject(s.project)
	if connector == nil || connector.NativeClient() == nil {
		return nil, errors.New("project is not a native Hub project")
	}
	return connector.NativeClient(), nil
}

func (s schedulerGoTestReceipts) Attest(ctx context.Context) (gotestreceipt.Attestation, error) {
	native, err := s.native()
	if err != nil {
		return gotestreceipt.Attestation{}, err
	}
	return validationclient.New(native).AttestGoTestReceipts(ctx)
}

func (s schedulerGoTestReceipts) Lookup(ctx context.Context, key string) ([]gotestreceipt.Candidate, error) {
	native, err := s.native()
	if err != nil {
		return nil, err
	}
	return validationclient.New(native).LookupGoTestReceipts(ctx, key)
}

func (s schedulerGoTestReceipts) Record(ctx context.Context, receipt gotestreceipt.Receipt) error {
	native, err := s.native()
	if err != nil {
		return err
	}
	return validationclient.New(native).RecordGoTestReceipt(ctx, receipt)
}
