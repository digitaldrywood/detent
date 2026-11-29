package platformstore

import "testing"

func TestKeyStreamWatchDuringMutation(t *testing.T) {
	t.Parallel()
	repository := &Repository{}
	before, releaseBefore := repository.WatchKeyStream("key_example", "org_example", "project_example")
	finish := repository.keyStreams.beginChange(keyStreamScope{key: "key_example"})
	during, releaseDuring := repository.WatchKeyStream("key_example", "org_example", "project_example")
	if !before() || !during() {
		t.Fatal("a stream registered before or during the mutation was allowed to write")
	}
	finish()
	after, releaseAfter := repository.WatchKeyStream("key_example", "org_example", "project_example")
	releaseBefore()
	releaseDuring()
	finishNext := repository.keyStreams.beginChange(keyStreamScope{key: "key_example"})
	if !after() {
		t.Fatal("releasing old registrations detached a stream registered after the mutation")
	}
	finishNext()
	releaseAfter()
	if got := len(repository.keyStreams.signals); got != 0 {
		t.Fatalf("idle scopes retained = %d, want 0", got)
	}
}
