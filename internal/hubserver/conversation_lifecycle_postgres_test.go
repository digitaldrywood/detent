package hubserver

type lifecycleSignalCoordinator struct {
	wakes chan<- string
}

func (c lifecycleSignalCoordinator) Available() bool           { return true }
func (c lifecycleSignalCoordinator) Wake(id string)            { c.wakes <- id }
func (lifecycleSignalCoordinator) Cancel(string) bool          { return false }
func (lifecycleSignalCoordinator) Hold(string) (func(), error) { return func() {}, nil }
func (lifecycleSignalCoordinator) Stop()                       {}

type lifecycleSignalControls struct{}

func (lifecycleSignalControls) Wake(string) {}
func (lifecycleSignalControls) Stop()       {}
