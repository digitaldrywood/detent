package workspace_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacerelay"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

// The terminal channel on the hub.
//
// It is tested against real sockets for the reason the rest of the relay is:
// what the hub has to get right is what happens between two connections --- one
// PTY per stream, never shared, authority re-asked per frame, the exit and the
// close that give a stream back, and a resume that finds the same shell. None
// of that is visible from a handler call.

// terminalFrameOf builds one person-originated terminal frame.
func terminalFrameOf(t *testing.T, kind, stream string, payload any) workspacesession.Frame {
	t.Helper()
	encoded, err := workspacesession.Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
	return workspacesession.Frame{
		Channel: workspacesession.ChannelTerminal, Stream: stream, Type: kind, Payload: encoded,
	}
}

// terminalOutputFrame is a runner's output span, base64 as the terminal contract
// requires: a PTY's bytes are text interleaved with escape sequences, and a
// span cut at a frame boundary routinely ends inside one.
func terminalOutputFrame(t *testing.T, stream, data string) workspacesession.Frame {
	t.Helper()
	return terminalFrameOf(t, workspacesession.TypeTerminalOutput, stream, workspacesession.TerminalOutput{
		Data: base64.StdEncoding.EncodeToString([]byte(data)), Encoding: workspacesession.EncodingBase64,
	})
}

// TestWorkspaceRelayRefusesATerminalOnARunningAttempt is the workspace session contract's rule:
// a workspace on an attempt that is still running is read-only and refuses a
// terminal, so a person cannot type into a worktree the model is editing.
func TestWorkspaceRelayRefusesATerminalOnARunningAttempt(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	f.markReadOnly(t)
	f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	if payload := errorPayload(t, person.receive()); payload.Code != workspacesession.CodeReadOnly {
		t.Fatalf("a terminal on a running attempt answered %+v, want read_only", payload)
	}
}

// TestWorkspaceRelayRefusesATerminalWhenTheSettingIsOff covers
// workspaces.terminal.enabled, which the terminal contract defaults to off. The runner
// here reports the capability and the workspace is not read-only: the setting
// is the only thing refusing.
func TestWorkspaceRelayRefusesATerminalWhenTheSettingIsOff(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminalReportedButDisabled)
	f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	if payload := errorPayload(t, person.receive()); payload.Code != workspacesession.CodeForbidden {
		t.Fatalf("a terminal with the setting off answered %+v, want forbidden", payload)
	}
}

// TestWorkspaceRelayRecordsATerminalSession covers the terminal contract's recording:
// the asciicast holds what the shell wrote and what the person typed, marked so
// a reader can tell them apart, and the relay session row points at where it
// may be read.
func TestWorkspaceRelayRecordsATerminalSession(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	person.send(terminalFrameOf(t, workspacesession.TypeTerminalInput, stream,
		workspacesession.TerminalInput{Data: "whoami\n"}))
	runner.receive()
	runner.send(terminalOutputFrame(t, stream, "runner\r\n"))
	person.receive()
	person.send(terminalFrameOf(t, workspacesession.TypeTerminalResize, stream,
		workspacesession.TerminalResize{Cols: 132, Rows: 43}))
	runner.receive()

	// The close is what completes the recording: a closed stream carries no
	// more events.
	person.send(workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Stream: stream, Type: workspacesession.TypeClose})
	person.receive()

	recordings := readTerminalRecordingsForTest(t, f, stream)
	if len(recordings) != 1 {
		t.Fatalf("recordings = %d, want one per terminal stream", len(recordings))
	}
	recording := recordings[0]
	if recording.Isolation != workspacesession.IsolationSandbox {
		t.Fatalf("recording isolation = %q, want the level the organization set", recording.Isolation)
	}
	lines := strings.Split(strings.TrimSpace(recording.Cast), "\n")
	if len(lines) < 4 {
		t.Fatalf("cast = %q, want a header and three events", recording.Cast)
	}
	var header workspacesession.AsciicastHeader
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("cast header %q: %v", lines[0], err)
	}
	if header.Version != workspacesession.AsciicastVersion || header.Width != 80 || header.Height != 24 {
		t.Fatalf("cast header = %+v, want asciicast v2 at the opened window", header)
	}
	codes := map[string]string{}
	for _, line := range lines[1:] {
		var event []any
		if err := json.Unmarshal([]byte(line), &event); err != nil || len(event) != 3 {
			t.Fatalf("cast event %q: %v", line, err)
		}
		code, _ := event[1].(string)
		data, _ := event[2].(string)
		codes[code] = data
	}
	// Recording cannot remove what the person typed, so input
	// is kept and marked rather than dropped.
	if codes[workspacesession.AsciicastInput] != "whoami\n" {
		t.Fatalf("cast input = %q, want what the person typed", codes[workspacesession.AsciicastInput])
	}
	if codes[workspacesession.AsciicastOutput] != "runner\r\n" {
		t.Fatalf("cast output = %q, want what the shell wrote", codes[workspacesession.AsciicastOutput])
	}
	if codes[workspacesession.AsciicastResize] != "132x43" {
		t.Fatalf("cast resize = %q, want the new window", codes[workspacesession.AsciicastResize])
	}

	// The relay session row references the recording, which is what the terminal contract
	// asks for.
	var artifact string
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		rows, err := reader.(postgres.RelayActionReader).RelaySessions(t.Context(), postgres.RelaySessionsInput{OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, WorkspaceID: f.workspace, Limit: 2})
		if err == nil {
			for _, row := range rows {
				if row.RecordingArtifact != "" {
					artifact = row.RecordingArtifact
				}
			}
		}
		return err
	}); err != nil {
		t.Fatalf("read recording_artifact: %v", err)
	}
	if !strings.Contains(artifact, "/terminal-recordings?relay_session=") {
		t.Fatalf("recording_artifact = %q, want the listing for this connection", artifact)
	}
}

// TestWorkspaceRelaySkipsRecordingWhenTheSettingIsOff covers
// workspaces.terminal.record: a terminal with it off is still a terminal, and
// it leaves nothing behind.
func TestWorkspaceRelaySkipsRecordingWhenTheSettingIsOff(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal, withoutRecording)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	runner.send(terminalOutputFrame(t, stream, "unrecorded"))
	person.receive()
	person.send(workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Stream: stream, Type: workspacesession.TypeClose})
	person.receive()

	if recordings := readTerminalRecordingsForTest(t, f, ""); len(recordings) != 0 {
		t.Fatalf("recordings = %d, want none with the setting off", len(recordings))
	}
}

// readTerminalRecordingsForTest reads the workspace's recordings, optionally
// narrowed to one stream.
type terminalRecordingResult struct {
	workspacerelay.TerminalRecording
	Cast string
}

func readTerminalRecordingsForTest(t *testing.T, f *relayFixture, stream string) []terminalRecordingResult {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/workspaces/"+f.workspace+"/terminal-recordings", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var listing struct {
		Recordings []workspacerelay.TerminalRecording `json:"recordings"`
	}
	hubfixture.Decode(t, response, &listing)
	var matched []terminalRecordingResult
	for _, row := range listing.Recordings {
		if stream != "" && row.StreamID != stream {
			continue
		}
		castResp := f.Hub.Request(t, http.MethodGet, f.Base+"/workspaces/"+f.workspace+"/terminal-recordings/"+row.ID, f.Token, nil)
		hubfixture.RequireStatus(t, castResp, http.StatusOK)
		matched = append(matched, terminalRecordingResult{TerminalRecording: row, Cast: castResp.Body.String()})
	}
	return matched
}

// TestWorkspaceTerminalRecordingEndpoints covers the two routes a recording is
// read through, including the audience narrowing the router cannot express.
func TestWorkspaceTerminalRecordingEndpoints(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t, withTerminal)
	runner := f.dialRunner(t)
	person := f.dialPerson(t)

	person.send(terminalOpenFrame())
	stream := runner.receive().Stream
	runner.send(terminalOutputFrame(t, stream, "recorded output"))
	person.receive()
	person.send(workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Stream: stream, Type: workspacesession.TypeClose})
	person.receive()

	response := f.Hub.Request(t, http.MethodGet,
		f.Base+"/workspaces/"+f.workspace+"/terminal-recordings", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var listing struct {
		Recordings []workspacerelay.TerminalRecording `json:"recordings"`
	}
	hubfixture.Decode(t, response, &listing)
	if len(listing.Recordings) != 1 {
		t.Fatalf("listing = %+v, want one recording", listing.Recordings)
	}
	recording := listing.Recordings[0]
	if recording.Artifact == "" || recording.Bytes <= 0 {
		t.Fatalf("recording = %+v, want a receipt and bytes behind it", recording)
	}

	response = f.Hub.Request(t, http.MethodGet,
		f.Base+"/workspaces/"+f.workspace+"/terminal-recordings/"+recording.ID, f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	if !strings.Contains(response.Body.String(), "recorded output") {
		t.Fatalf("recording body = %q, want the shell's output", response.Body.String())
	}
	// The bytes are the recording rather than an envelope around it: a reader
	// plays them or pipes them into asciinema.
	if contentType := response.Header().Get("Content-Type"); !strings.Contains(contentType, "asciicast") {
		t.Fatalf("content type = %q, want an asciicast", contentType)
	}

	response = f.Hub.Request(t, http.MethodGet,
		f.Base+"/workspaces/"+f.workspace+"/terminal-recordings/termrec_absent", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusNotFound)
}

// resumeFrame is a person's resume for one stream.
