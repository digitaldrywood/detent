//go:build !darwin

package hookproc

type hookProcessInstances struct{}

func (*hookProcessInstances) close() {}
