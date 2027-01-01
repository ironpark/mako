// Package protocol is the messages spoken between mako front-ends, daemons,
// and peer daemons, and their framing. The messages are generated from
// proto/mako/v2 (`make proto`), into this package: mako uses them as they
// are, on the wire and off it. This file and its neighbours add the framing,
// the constants the messages' string fields take, and helpers. See
// docs/protocol.md.
//
// The messages are protobuf messages, and so are used by pointer: copying
// one, or comparing two with ==, is wrong. proto.Equal compares them, and
// proto.Clone copies one to change.
package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MaxFrameSize caps a single frame so a peer cannot force an allocation storm.
const MaxFrameSize = 8 << 20

// ErrDaemonInUse indicates that another daemon already holds the directory lock
// or listens on the Unix socket.
var ErrDaemonInUse = errors.New("a daemon already listens there")

// Type is the kind of message an Envelope carries: the name of its body's
// field.
type Type string

const (
	TypeHello                   Type = "hello"
	TypeWelcome                 Type = "welcome"
	TypeError                   Type = "error"
	TypeListNodes               Type = "list_nodes"
	TypeNodes                   Type = "nodes"
	TypeWatch                   Type = "watch"
	TypeChanged                 Type = "changed"
	TypeAccess                  Type = "access"
	TypeAccessInfo              Type = "access_info"
	TypeGetWorkspace            Type = "get_workspace"
	TypeWorkspace               Type = "workspace"
	TypeLayoutDecision          Type = "layout_decision"
	TypeListSess                Type = "list_sessions"
	TypeSessions                Type = "sessions"
	TypeOpenSession             Type = "open_session"
	TypeSessionInfo             Type = "session_info"
	TypeCloseSess               Type = "close_session"
	TypeRenameSess              Type = "rename_session"
	TypeAnswerApproval          Type = "answer_approval"
	TypeSend                    Type = "send"
	TypeAnswerQuestion          Type = "answer_question"
	TypeAnswerDialog            Type = "answer_dialog"
	TypeConfigureAgent          Type = "configure_agent"
	TypeSleepSession            Type = "sleep_session"
	TypeResumeSession           Type = "resume_session"
	TypeSeeSession              Type = "see_session"
	TypeAttach                  Type = "attach"
	TypeInput                   Type = "input"
	TypeOutput                  Type = "output"
	TypeResize                  Type = "resize"
	TypePauseOutput             Type = "pause_output"
	TypeSnapshot                Type = "snapshot"
	TypeExited                  Type = "exited"
	TypeListDir                 Type = "list_dir"
	TypeDir                     Type = "dir"
	TypeWatchFiles              Type = "watch_files"
	TypeFilesChanged            Type = "files_changed"
	TypeReadFile                Type = "read_file"
	TypeFile                    Type = "file"
	TypeWriteFile               Type = "write_file"
	TypeFileOp                  Type = "file_op"
	TypeSearch                  Type = "search"
	TypeSearchResult            Type = "search_result"
	TypeStageFile               Type = "stage_file"
	TypeStaged                  Type = "staged"
	TypeTunnel                  Type = "tunnel"
	TypeTunneled                Type = "tunneled"
	TypeGitStatus               Type = "git_status"
	TypeGitChanges              Type = "git_changes"
	TypeGitDiff                 Type = "git_diff"
	TypeDiff                    Type = "diff"
	TypeGitLog                  Type = "git_log"
	TypeGitHistory              Type = "git_history"
	TypeGitShow                 Type = "git_show"
	TypeGitCommitInfo           Type = "git_commit_info"
	TypeGitRun                  Type = "git_run"
	TypeGitResult               Type = "git_result"
	TypeGitScopedChanges        Type = "git_scoped_changes"
	TypeGitScopedChangesResult  Type = "git_scoped_changes_result"
	TypeGitDiffSearch           Type = "git_diff_search"
	TypeGitDiffSearchResult     Type = "git_diff_search_result"
	TypeGitSnapshot             Type = "git_snapshot"
	TypeGitSnapshotResult       Type = "git_snapshot_result"
	TypeListCommands            Type = "list_commands"
	TypeCommands                Type = "commands"
	TypeReadChat                Type = "read_chat"
	TypeChat                    Type = "chat"
	TypeForgeList               Type = "forge_list"
	TypeForgeItems              Type = "forge_items"
	TypeForgeView               Type = "forge_view"
	TypeForgeDetail             Type = "forge_detail"
	TypeForgeRun                Type = "forge_run"
	TypeForgeBranchStatus       Type = "forge_branch_status"
	TypeForgeBranchStatusResult Type = "forge_branch_status_result"
	TypeListDevices             Type = "list_devices"
	TypeDevices                 Type = "devices"
	TypeBorrow                  Type = "borrow"
	TypeLease                   Type = "lease"
	TypeGiveBack                Type = "give_back"
	TypeListLeases              Type = "list_leases"
	TypeLeases                  Type = "leases"
	TypeClaim                   Type = "claim"
	TypeClaimed                 Type = "claimed"
	TypeDeviceConn              Type = "device_conn"
	TypeDeviceListen            Type = "device_listen"
	TypeDeviceAccept            Type = "device_accept"
)

const (
	TypeReadProjectAgents             Type = "read_project_agents"
	TypeProjectAgents                 Type = "project_agents"
	TypeSetProjects                   Type = "set_projects"
	TypeProjects                      Type = "projects"
	TypeRelayAgentMessage             Type = "relay_agent_message"
	TypeAgentMessage                  Type = "agent_message"
	TypeWatchChat                     Type = "watch_chat"
	TypeChatLive                      Type = "chat_live"
	TypeListAgentModels               Type = "list_agent_models"
	TypeAgentModels                   Type = "agent_models"
	TypeInspectAgentHome              Type = "inspect_agent_home"
	TypeAgentHomeInfo                 Type = "agent_home_info"
	TypeMigrateAgentHome              Type = "migrate_agent_home"
	TypeAgentHomeMigrated             Type = "agent_home_migrated"
	TypeRunAgentPrompt                Type = "run_agent_prompt"
	TypeAgentPromptResult             Type = "agent_prompt_result"
	TypeListProviders                 Type = "list_providers"
	TypeProviders                     Type = "providers"
	TypeProviderAction                Type = "provider_action"
	TypeRunDecision                   Type = "run_decision"
	TypeDecisionResult                Type = "decision_result"
	TypeSyncPluginConfig              Type = "sync_plugin_config"
	TypePluginConfigSyncState         Type = "plugin_config_sync_state"
	TypeSyncAgentConfig               Type = "sync_agent_config"
	TypeAgentSyncState                Type = "agent_sync_state"
	TypeRelaySpawnAgent               Type = "relay_spawn_agent"
	TypeRelayStopAgent                Type = "relay_stop_agent"
	TypeReadAccountUsage              Type = "read_account_usage"
	TypeAccountUsage                  Type = "account_usage"
	TypeRewindSession                 Type = "rewind_session"
	TypeGoalAction                    Type = "goal_action"
	TypeListRoutines                  Type = "list_routines"
	TypeRoutines                      Type = "routines"
	TypeRoutineAction                 Type = "routine_action"
	TypeSubscribeSession              Type = "subscribe_session"
	TypeHostSubscribed                Type = "host_subscribed"
	TypeHostEvent                     Type = "host_event"
	TypeSessionAction                 Type = "session_action"
	TypeSessionActionResult           Type = "session_action_result"
	TypeListPolicies                  Type = "list_policies"
	TypeSetPolicies                   Type = "set_policies"
	TypePolicies                      Type = "policies"
	TypeRepoTrust                     Type = "repo_trust"
	TypeRepoTrustInfo                 Type = "repo_trust_info"
	TypeAskSideQuestion               Type = "ask_side_question"
	TypeSideQuestionAnswer            Type = "side_question_answer"
	TypeOMPAction                     Type = "omp_action"
	TypeOMPActionResult               Type = "omp_action_result"
	TypeSetSessionParent              Type = "set_session_parent"
	TypeSwitchSessionAgent            Type = "switch_session_agent"
	TypeSwitchSessionAgentResult      Type = "switch_session_agent_result"
	TypeListMCPExtensionConfigs       Type = "list_mcp_extension_configs"
	TypeMCPExtensionConfigs           Type = "mcp_extension_configs"
	TypeTestSSHHost                   Type = "test_ssh_host"
	TypeSSHHostTestResult             Type = "ssh_host_test_result"
	TypeInstallSSHHost                Type = "install_ssh_host"
	TypeSSHHostInstallEvent           Type = "ssh_host_install_event"
	TypeListMetaPrompts               Type = "list_meta_prompts"
	TypeMetaPrompts                   Type = "meta_prompts"
	TypeSaveMetaPrompt                Type = "save_meta_prompt"
	TypeMetaPromptSaved               Type = "meta_prompt_saved"
	TypeDeleteMetaPrompt              Type = "delete_meta_prompt"
	TypeMetaPromptDeleted             Type = "meta_prompt_deleted"
	TypeRunMetaPrompt                 Type = "run_meta_prompt"
	TypeMetaPromptEvent               Type = "meta_prompt_event"
	TypeListInstructions              Type = "list_instructions"
	TypeInstructions                  Type = "instructions"
	TypeSaveInstruction               Type = "save_instruction"
	TypeInstructionSaved              Type = "instruction_saved"
	TypeDeleteInstruction             Type = "delete_instruction"
	TypeInstructionDeleted            Type = "instruction_deleted"
	TypePreviewInstructions           Type = "preview_instructions"
	TypeInstructionPreview            Type = "instruction_preview"
	TypeGetTextModel                  Type = "get_text_model"
	TypeTextModelStatus               Type = "text_model_status"
	TypeSetTextModel                  Type = "set_text_model"
	TypeTestTextModel                 Type = "test_text_model"
	TypeTextModelTestResult           Type = "text_model_test_result"
	TypePromoteToWorktree             Type = "promote_to_worktree"
	TypePromoteToWorktreeResult       Type = "promote_to_worktree_result"
	TypeShutdownDaemon                Type = "shutdown_daemon"
	TypeShutdownDaemonResult          Type = "shutdown_daemon_result"
	TypeCaptureSession                Type = "capture_session"
	TypeCapturedScreen                Type = "captured_screen"
	TypeWaitSession                   Type = "wait_session"
	TypeBranchSessionFromTurn         Type = "branch_session_from_turn"
	TypeBranchSessionResult           Type = "branch_session_result"
	TypeListWorktreeLeftovers         Type = "list_worktree_leftovers"
	TypeWorktreeLeftovers             Type = "worktree_leftovers"
	TypeResolveWorktreeLeftover       Type = "resolve_worktree_leftover"
	TypeResolveWorktreeLeftoverResult Type = "resolve_worktree_leftover_result"
	TypeReadUsageAnalytics            Type = "read_usage_analytics"
	TypeUsageAnalytics                Type = "usage_analytics"
	TypeListCoreProcesses             Type = "list_core_processes"
	TypeCoreProcesses                 Type = "core_processes"
	TypeKillCoreProcess               Type = "kill_core_process"
	TypeKillCoreProcessResult         Type = "kill_core_process_result"
	TypeWatchMessages                 Type = "watch_messages"
	TypeSessionMessages               Type = "session_messages"
	TypeSendAgentMessage              Type = "send_agent_message"
	TypeListSessionProcesses          Type = "list_session_processes"
	TypeSessionProcesses              Type = "session_processes"
	TypeKillSessionProcess            Type = "kill_session_process"
	TypeKillSessionProcessResult      Type = "kill_session_process_result"
	TypeOpenTarget                    Type = "open_target"
	TypeOpenTargetResult              Type = "open_target_result"
	TypeWatchOpenTargets              Type = "watch_open_targets"
	TypeOpenTargetEvent               Type = "open_target_event"
	TypeRunDoctor                     Type = "run_doctor"
	TypeDoctorReport                  Type = "doctor_report"
	TypeExportDiagnosticBundle        Type = "export_diagnostic_bundle"
	TypeDiagnosticBundleResult        Type = "diagnostic_bundle_result"
	TypeListExternalACPSessions       Type = "list_external_acp_sessions"
	TypeExternalACPSessions           Type = "external_acp_sessions"
	TypeImportExternalACPSession      Type = "import_external_acp_session"
	TypeImportedExternalACPSession    Type = "imported_external_acp_session"
	TypeForwardDial                   Type = "forward_dial"
	TypeForwardConnected              Type = "forward_connected"
	TypeRemoteForwardListen           Type = "remote_forward_listen"
	TypeRemoteForwardEvent            Type = "remote_forward_event"
	TypeRemoteForwardAccept           Type = "remote_forward_accept"
	TypeDetectSessionPorts            Type = "detect_session_ports"
	TypeDetectedSessionPorts          Type = "detected_session_ports"
	TypeForwardSSHAgent               Type = "forward_ssh_agent"
	TypeListCustomActions             Type = "list_custom_actions"
	TypeCustomActions                 Type = "custom_actions"
	TypeRunCustomAction               Type = "run_custom_action"
	TypeCustomActionResult            Type = "custom_action_result"
	TypeWatchActionPrompts            Type = "watch_action_prompts"
	TypeActionPromptEvent             Type = "action_prompt_event"
	TypeAnswerActionPrompt            Type = "answer_action_prompt"
	TypeRelayPlanStart                Type = "relay_plan_start"
	TypePlannedStart                  Type = "planned_start"
	TypeAnswerActionPromptResult      Type = "answer_action_prompt_result"
)

// OpenTarget kinds.
const (
	OpenKindURL  = "url"
	OpenKindFile = "file"
)

// Doctor check and report status values.
const (
	DoctorStatusOK   = "OK"
	DoctorStatusWarn = "WARN"
	DoctorStatusFail = "FAIL"
)

// Kinds of an ActionPrompt.
const (
	ActionPromptKindInput = "input"
	ActionPromptKindPick  = "pick"
)

// CaptureSession output formats.
const (
	CaptureFormatText = "text"
	CaptureFormatHTML = "html"
	CaptureFormatVT   = "vt"
)

// The ops of a RepoTrust.
const (
	RepoTrustShow   = ""       // the file at path, as it reads, and whether it is trusted so
	RepoTrustAllow  = "trust"  // the file at path as it reads, which must hash to sha256
	RepoTrustRevoke = "revoke" // the file at path, or every file of the repository there
	RepoTrustList   = "list"   // every file trusted
)

// Newer reports whether the edit made at version v on node is newer than
// the one at version w on other: the later wins, and of two at once, the
// greater node's.
func Newer(v int64, node string, w int64, other string) bool {
	return v > w || v == w && node > other
}

// body is the Envelope's oneof, and bodyFields its fields by the Type they
// carry. Package variables are set before the generated files' init
// functions run, so body asks for the descriptors to be built first.
var (
	body = func() protoreflect.OneofDescriptor {
		file_mako_v2_envelope_proto_init()
		return (&Envelope{}).ProtoReflect().Descriptor().Oneofs().ByName("body")
	}()
	bodyFields = func() map[Type]protoreflect.FieldDescriptor {
		out := make(map[Type]protoreflect.FieldDescriptor, body.Fields().Len())
		for i := range body.Fields().Len() {
			fd := body.Fields().Get(i)
			out[Type(fd.Name())] = fd
		}
		return out
	}()
)

// Type is the kind of message e carries, "" for a body this build does not
// know, as a newer peer's.
func (e *Envelope) Type() Type {
	if fd := e.ProtoReflect().WhichOneof(body); fd != nil {
		return Type(fd.Name())
	}
	return ""
}

// Encode makes an Envelope of type t carrying msg, which must be the type's
// message; nil sends it empty. msg is carried as it is, not copied.
func Encode(t Type, id string, msg proto.Message) (*Envelope, error) {
	fd, ok := bodyFields[t]
	if !ok {
		return nil, fmt.Errorf("protocol: no message type %q", t)
	}
	env := &Envelope{Id: id}
	m := env.ProtoReflect()
	if msg == nil {
		m.Set(fd, m.NewField(fd))
		return env, nil
	}
	if got := msg.ProtoReflect().Descriptor().FullName(); got != fd.Message().FullName() {
		return nil, fmt.Errorf("protocol: %s carries %s, not %s", t, fd.Message().FullName(), got)
	}
	m.Set(fd, protoreflect.ValueOfMessage(msg.ProtoReflect()))
	return env, nil
}

// Body is the message env carries, as T: the message itself, not a copy.
// A body of another type is an error.
func Body[T proto.Message](env *Envelope) (T, error) {
	var zero T
	m := env.ProtoReflect()
	fd := m.WhichOneof(body)
	if fd == nil {
		return zero, errors.New("protocol: an envelope with no message")
	}
	msg, ok := m.Get(fd).Message().Interface().(T)
	if !ok {
		return zero, fmt.Errorf("protocol: %s carries %s, not %T", fd.Name(), fd.Message().FullName(), zero)
	}
	return msg, nil
}

// WriteFrame writes one frame: the envelope's length, as a big-endian
// uint32, then the envelope. With pack, a frame that compresses well goes
// compressed, as frames between daemons do.
func WriteFrame(w io.Writer, env *Envelope, pack bool) error {
	size := proto.Size(env)
	if size > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", size)
	}
	buf := getFrame()
	defer putFrame(buf)
	frame := binary.BigEndian.AppendUint32(slices.Grow((*buf)[:0], 4+size), uint32(size))
	// The size was just computed, so marshalling need not again.
	frame, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(frame, env)
	*buf = frame
	if err != nil {
		return err
	}
	if pack {
		if small, ok := packed(frame[4:]); ok {
			frame = binary.BigEndian.AppendUint32(frame[:0], uint32(len(small))|packedBit)
			frame = append(frame, small...)
		}
	}
	_, err = w.Write(frame)
	return err
}

// WriteStreamed writes one frame packed as p's next piece, for a reader
// that asked for its stream so packed.
func WriteStreamed(w io.Writer, env *Envelope, p *Packer) error {
	size := proto.Size(env)
	if size > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", size)
	}
	plainBuf := getFrame()
	defer putFrame(plainBuf)
	plain, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(slices.Grow((*plainBuf)[:0], size), env)
	*plainBuf = plain
	if err != nil {
		return err
	}
	if len(plain) > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", len(plain))
	}
	frameBuf := getFrame()
	defer putFrame(frameBuf)
	frame := slices.Grow((*frameBuf)[:0], 4+len(plain)/4)[:4]
	*frameBuf = frame
	frame, err = p.pack(frame, plain)
	if frame != nil {
		*frameBuf = frame
	}
	if err != nil {
		return err
	}
	if len(frame)-4 > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", len(frame)-4)
	}
	binary.BigEndian.PutUint32(frame, uint32(len(frame)-4)|streamedBit)
	_, err = w.Write(frame)
	return err
}

// ReadFrame reads one frame, compressed or not. An envelope whose body
// this build does not know, from a newer peer, has no Type, which a daemon
// answers as unsupported.
func ReadFrame(r io.Reader) (*Envelope, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n&streamedBit != 0 {
		// Only the daemon that asked for them reads streamed frames, with
		// UnpackFrames.
		return nil, errors.New("frame: streamed on a stream that did not ask for it")
	}
	packed := n&packedBit != 0
	n &^= packedBit
	if n > MaxFrameSize {
		return nil, fmt.Errorf("frame too large: %d bytes", n)
	}
	room := getFrame()
	defer putFrame(room)
	*room = slices.Grow((*room)[:0], int(n))[:n]
	buf := *room
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if packed {
		var err error
		if buf, err = Decompress(buf); err != nil {
			return nil, fmt.Errorf("frame: %w", err)
		}
	}
	env := &Envelope{}
	if err := proto.Unmarshal(buf, env); err != nil {
		return nil, err
	}
	return env, nil
}

// frames is the room frames are written and read in, which a frame is done
// with once written, or once unmarshalled: proto.Unmarshal copies the
// bytes and strings it reads out. Only the room of a frame up to
// maxPooledFrame goes back, so that one as large as MaxFrameSize is not
// held on to.
var frames = sync.Pool{New: func() any { return new([]byte) }}

const maxPooledFrame = 64 << 10

func getFrame() *[]byte { return frames.Get().(*[]byte) }

func putFrame(b *[]byte) {
	if cap(*b) <= maxPooledFrame {
		frames.Put(b)
	}
}

// UnpackFrames copies the frames src carries to dst until src ends,
// decompressing those that came compressed, streamed or not, for a reader
// that takes only the plain form, as a front-end on its daemon's socket.
func UnpackFrames(dst io.Writer, src io.Reader) error {
	var hdr [4]byte
	var stream Unpacker
	defer stream.Close()
	for {
		if _, err := io.ReadFull(src, hdr[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if err := unpackOneFrame(dst, src, &hdr, &stream); err != nil {
			return err
		}
	}
}

func unpackOneFrame(dst io.Writer, src io.Reader, hdr *[4]byte, stream *Unpacker) error {
	n := binary.BigEndian.Uint32(hdr[:])
	packed, streamed := n&packedBit != 0, n&streamedBit != 0
	n &^= packedBit | streamedBit
	if n > MaxFrameSize {
		return fmt.Errorf("frame too large: %d bytes", n)
	}
	inRoom := getFrame()
	defer putFrame(inRoom)
	*inRoom = slices.Grow((*inRoom)[:0], 4+int(n))[:4+int(n)]
	in := *inRoom
	if _, err := io.ReadFull(src, in[4:]); err != nil {
		return err
	}
	out := in
	switch {
	case packed && streamed:
		return errors.New("frame: both packed and streamed")
	case packed:
		outRoom := getFrame()
		defer putFrame(outRoom)
		prefix := slices.Grow((*outRoom)[:0], 4)[:4]
		*outRoom = prefix
		body, err := decompressTo(prefix, in[4:])
		if body != nil {
			*outRoom = body
		}
		if err != nil {
			return fmt.Errorf("frame: %w", err)
		}
		if len(body)-4 > MaxFrameSize {
			return fmt.Errorf("frame too large: %d bytes", len(body)-4)
		}
		out = body
	case streamed:
		outRoom := getFrame()
		defer putFrame(outRoom)
		prefix := slices.Grow((*outRoom)[:0], 4)[:4]
		*outRoom = prefix
		body, err := stream.unpackTo(prefix, in[4:])
		if body != nil {
			*outRoom = body
		}
		if err != nil {
			return fmt.Errorf("frame: %w", err)
		}
		if len(body)-4 > MaxFrameSize {
			return fmt.Errorf("frame too large: %d bytes", len(body)-4)
		}
		out = body
	}
	binary.BigEndian.PutUint32(out, uint32(len(out)-4))
	_, err := dst.Write(out)
	return err
}

// CodedError is a failure a requester may act on by its Code, which
// crosses the wire in Error.Code: from a handler's error to the requester,
// through any daemon relaying it.
type CodedError struct {
	Code    string
	Message string
	// Args are what the code's sentence names, for a front-end to say it
	// in its user's language.
	Args []string
}

func (e *CodedError) Error() string { return e.Message }

// RemotePrefix marks what a daemon said of a request, as its asker reads it,
// from the request failing on the way to the daemon.
const RemotePrefix = "remote: "

// RemoteMessage is a daemon's error msg as its asker reads it: marked once,
// however many daemons passed it on, as how many did says nothing to act on.
func RemoteMessage(msg string) string {
	for {
		rest, ok := strings.CutPrefix(msg, RemotePrefix)
		if !ok {
			return RemotePrefix + msg
		}
		msg = rest
	}
}

// HasCode reports whether err is a CodedError with code.
func HasCode(err error, code string) bool {
	var ce *CodedError
	return errors.As(err, &ce) && ce.Code == code
}

// WriteError is a shorthand for sending a TypeError frame.
func WriteError(w io.Writer, id string, err error) error {
	// An error may quote what a server, a registry or a plugin wrote.
	e := &Error{Message: Printable(err.Error())}
	if ce, ok := errors.AsType[*CodedError](err); ok {
		e.Code = ce.Code
		for _, a := range ce.Args {
			e.Args = append(e.Args, Printable(a))
		}
	}
	env, encErr := Encode(TypeError, id, e)
	if encErr != nil {
		return encErr
	}
	return WriteFrame(w, env, false)
}

// Codes of an Error.
const (
	// CodeChanged is a WriteFile, or a RepoTrust that trusts a file,
	// refused because the file changed since it was read.
	CodeChanged = "changed"
	// CodeUnsupported is a request its daemon does not know, being older
	// than the requester.
	CodeUnsupported = "unsupported"
	// CodeNoPlugin is a block of a plugin the node does not have, which
	// asking again will not change until the plugin is installed.
	CodeNoPlugin = "no_plugin"
	// CodeAuthError is a provider authentication failure on the host (e.g.
	// expired OAuth session), separate from Mako node access.
	CodeAuthError = "auth_error"
	// CodeNotTaken is a session action its session's host refused: it
	// changed nothing, and sending it again changes nothing either. Any
	// other error of one, as a daemon passing it on fails, may come after
	// the host took it.
	CodeNotTaken = "not_taken"
	// CodeDeliveryUncertain is a session action whose request bytes were
	// already written to the agent backend before the acknowledgment was
	// lost or timed out. Callers must treat it as settled (do not auto-retry
	// and do not restore the draft as unsent).
	CodeDeliveryUncertain = "delivery_uncertain"
	// CodeConflict is a request refused because another exclusive attachment
	// or in-flight operation with the same identifier is already active (such
	// as a concurrent ForwardSSHAgent stream or duplicate custom action run_id).
	CodeConflict = "conflict"
	// CodeNotKept answers a ResumeSession with reopen of a closed session its
	// node no longer keeps: asking again will not bring it back.
	CodeNotKept = "not_kept"
	// CodeBusy is a move of a session refused because something in it is at
	// work, which the move would cut off: asked again later, it may go.
	CodeBusy = "busy"
	// CodeCallerUnknown is a start for an agent of another node that the node
	// asked does not know as running in that project: one just started may be
	// heard of in a moment.
	CodeCallerUnknown = "caller_unknown"
	// CodeNodeUnreachable is a request a daemon could not pass on to the
	// node it names, or had no answer to from it: see NodeUnreachable.
	// Asked again, it may go: the link is made anew meanwhile.
	CodeNodeUnreachable = "node_unreachable"
)

// How far a request passed on to a node got, a CodeNodeUnreachable's second
// arg. Only at ReachReply was the request sent: at the others the node was
// asked nothing.
const (
	ReachLink   = "link"   // no link to the node
	ReachTrust  = "trust"  // the node did not introduce itself over it
	ReachStream = "stream" // the link carried no stream for the request
	ReachReply  = "reply"  // the request went, and no answer came
)

// NodeUnreachable is the failure of a request passed on to the node named
// node, at stage, by cause: a CodeNodeUnreachable whose args are the node's
// name, the stage, and what cause says when it is not that time ran out,
// "" when it is. Its message says the same in English, for a front-end that
// does not know the code.
//
// A request that fails on its way to a node fails most often by a deadline,
// its asker's own passed on, and "context deadline exceeded" says neither
// which node nor how far the request got: no link, a link that carries no
// stream, or a node that took the request and did not answer. The cause is
// not kept, only said: the error is what the asker is told, and is not
// taken for the asker's own stream closing, as an io.EOF from the node's is.
func NodeUnreachable(node, stage string, cause error) *CodedError {
	why := ""
	if !timedOut(cause) {
		why = BriefCause(cause)
	}
	var msg string
	switch {
	case stage == ReachReply && why == "":
		msg = node + " did not answer in time"
	case stage == ReachReply:
		msg = "no answer from " + node + ": " + why
	case stage == ReachLink && why == "":
		msg = "could not reach " + node + ": linking to it timed out"
	case stage == ReachLink:
		msg = "could not reach " + node + ": no link to it: " + why
	case stage == ReachTrust && why == "":
		msg = "could not reach " + node + ": it did not introduce itself in time"
	case stage == ReachTrust:
		msg = "could not reach " + node + ": it did not introduce itself: " + why
	case why == "":
		msg = "could not reach " + node + ": opening a stream to it timed out"
	default:
		msg = "could not reach " + node + ": no stream to it: " + why
	}
	return &CodedError{Code: CodeNodeUnreachable, Message: msg, Args: []string{node, stage, why}}
}

// NodeUnreachableOf is what a CodeNodeUnreachable says: the node, the stage,
// and the cause, "" for time run out; false for another error.
func NodeUnreachableOf(err error) (node, stage, why string, ok bool) {
	ce, isCoded := errors.AsType[*CodedError](err)
	if !isCoded || ce.Code != CodeNodeUnreachable || len(ce.Args) < 2 {
		return "", "", "", false
	}
	if len(ce.Args) > 2 {
		why = ce.Args[2]
	}
	return ce.Args[0], ce.Args[1], why, true
}

// timedOut reports whether err is time running out: a context's deadline,
// a connection's, or a timer of the failing side's own.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// BriefCause is what err says, on one line, each thing once: a dial that
// tries several ways at once joins what each said to what ended them all,
// as many lines saying the same.
func BriefCause(err error) string {
	if err == nil {
		return ""
	}
	var said []string
	for line := range strings.SplitSeq(err.Error(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || slices.ContainsFunc(said, func(s string) bool { return s == line || strings.HasSuffix(s, ": "+line) }) {
			continue
		}
		// A line that says more of one already said takes its place.
		said = slices.DeleteFunc(said, func(s string) bool { return strings.HasSuffix(line, ": "+s) })
		said = append(said, line)
	}
	return strings.Join(said, "; ")
}

// HasFeature reports whether a node speaks a protocol extension.
func (n *Node) HasFeature(feature string) bool {
	return slices.Contains(n.GetFeatures(), feature)
}

// SessionState is the lifecycle stage of a session, SessionInfo.State.
type SessionState = string

const (
	StateStopped  SessionState = "stopped" // restored metadata; starts on attach
	StateStarting SessionState = "starting"
	StateRunning  SessionState = "running"
	StateExited   SessionState = "exited"
)

// Operations of a FileOp.
const (
	FileCreate = "create" // an empty file, which must not exist yet
	FileMkdir  = "mkdir"  // a folder, which must not exist yet
	FileRename = "rename" // to To, which must not exist yet
	FileDelete = "delete" // a file, or a folder and all it holds
	FileCopy   = "copy"   // to To, which must not exist yet: a file, or a folder and all it holds
)

// Change kinds of a GitFile.
const (
	GitAdded    = "added" // new to the index or untracked
	GitModified = "modified"
	GitDeleted  = "deleted"
	GitRenamed  = "renamed"
	// GitConflicted is a file a merge, rebase, cherry-pick or revert left
	// with conflicts to resolve.
	GitConflicted = "conflicted"
)

// Diff scopes supported by GitScopedChanges, GitDiffSearch, Diff, and PluginOpen
// (revision 64).
const (
	DiffScopeUncommitted = "uncommitted"
	DiffScopeLatestTurn  = "latest_turn"
	DiffScopeCommit      = "commit"
	DiffScopeBranch      = "branch"
)

// Operations of a GitRun.
const (
	GitOpCommit   = "commit"
	GitOpPush     = "push"
	GitOpPull     = "pull" // fast-forward only, or rebasing with Rebase
	GitOpFetch    = "fetch"
	GitOpCheckout = "checkout"
	GitOpBranch   = "branch" // creates Branch at Commit, or HEAD, and checks it out
	GitOpDiscard  = "discard_hunk"
	GitOpMerge    = "merge"           // a worktree's branch into its base, in the main work tree
	GitOpPR       = "pull_request"    // pushes a worktree's branch and opens a pull request of it
	GitOpRemoveWT = "remove_worktree" // a worktree with no changes left, and its merged branch; with Force, changes and an unmerged branch too

	GitOpDiscardFiles    = "discard_files"    // Paths' changes, and untracked files themselves
	GitOpIgnore          = "ignore"           // adds Paths to the root's .gitignore
	GitOpStash           = "stash"            // every change, untracked files too, as Message
	GitOpStashApply      = "stash_apply"      // Stash, kept
	GitOpStashPop        = "stash_pop"        // Stash, dropped once applied
	GitOpStashDrop       = "stash_drop"       // Stash
	GitOpTrack           = "track"            // checks out a remote branch, Branch as "origin/name", tracking it
	GitOpDeleteBranch    = "delete_branch"    // Branch, unmerged too with Force
	GitOpMergeBranch     = "merge_branch"     // Branch into the one checked out
	GitOpRebase          = "rebase"           // the branch checked out onto Branch
	GitOpRestack         = "restack"          // Branches, a stack bottom first, each onto the one below, the bottom onto Branch; pushed with Force
	GitOpDetach          = "detach"           // checks out Commit, on no branch
	GitOpCherryPick      = "cherry_pick"      // Commit onto the branch checked out
	GitOpRevert          = "revert"           // Commit, as a new commit
	GitOpTag             = "tag"              // Tag at Commit, annotated with Message if any
	GitOpContinue        = "continue"         // the operation under way, its conflicts resolved
	GitOpAbort           = "abort"            // the operation under way
	GitOpReset           = "reset"            // resets HEAD to Commit with ResetMode ("soft" or "mixed" only)
	GitOpResolveConflict = "resolve_conflict" // checks out ConflictSide ("ours" or "theirs") for conflicted Paths and stages them
	GitOpClone           = "clone"            // clones Message (a git URL) into Root (destination folder)
	GitOpAuth            = "auth"             // caches/approves HTTPS git credentials carried as JSON in Message

	// Checkpoints are snapshots of a work tree, which the daemon takes as
	// each turn of an agent's starts (gitops's CaptureSnapshot).
	GitOpRestoreCheckpoint = "restore_checkpoint" // the files of Root and under it as checkpoint Commit has them, after a safety snapshot it returns as JSON
	GitOpListCheckpoints   = "list_checkpoints"   // Message's (a session ID) and Root's restores' checkpoints, newest first, as JSON
	GitOpDraftContext      = "draft_context"      // collects hardened bounded diff/log context for drafting commit (Message="commit") or PR (Message="pr", Branch=base) text
)

// Reset modes allowed by GitOpReset (hard reset is never allowed).
const (
	GitResetSoft  = "soft"
	GitResetMixed = "mixed"
)

// Conflict resolution sides allowed by GitOpResolveConflict.
const (
	GitConflictOurs   = "ours"
	GitConflictTheirs = "theirs"
)

// What a ForgeList and a ForgeView are of.
const (
	ForgePR      = "pr"
	ForgeIssue   = "issue"
	ForgeRuns    = "run"     // a workflow run of the forge's Actions
	ForgeRelease = "release" // a repository release
)

// ForgeOrderCreated is the ForgeList.order that lists the newest opened
// pull requests or issues first.
const ForgeOrderCreated = "created"

// Operations of a ForgeRun.
const (
	ForgeOpCreatePR      = "pr_create"      // pushes the branch checked out and opens a pull request of it into Base
	ForgeOpCheckout      = "pr_checkout"    // checks out pull request Number's branch
	ForgeOpFetchPR       = "pr_fetch"       // fetches pull request Number's head; replies with its commit
	ForgeOpComment       = "comment"        // Body on pull request or issue Number, as Kind says
	ForgeOpReview        = "review"         // reviews pull request Number as Review says, with Body
	ForgeOpRerun         = "run_rerun"      // runs run Number again, only its failed jobs with Failed
	ForgeOpCancel        = "run_cancel"     // cancels run Number
	ForgeOpFailedLogs    = "run_log"        // replies with the logs of run Number's failed steps
	ForgeOpViewed        = "file_viewed"    // marks Paths of pull request Number viewed by the reader
	ForgeOpUnviewed      = "file_unviewed"  // marks Paths of pull request Number not viewed
	ForgeOpBase          = "pr_base"        // moves pull request Number onto Base
	ForgeOpMerge         = "pr_merge"       // merges pull request Number as Method says
	ForgeOpMergeStack    = "stack_merge"    // merges Numbers, a stack bottom first, each onto the bottom's base first
	ForgeOpDiff          = "pr_diff"        // replies with pull request Number's change, a unified diff
	ForgeOpCreateRelease = "release_create" // creates a release at Tag (targeting Base if set)
	ForgeOpDeleteRelease = "release_delete" // deletes release Number
	ForgeOpCreateIssue   = "issue_create"   // opens an issue with Title, Body, Labels, Assignees
	ForgeOpPRDraft       = "pr_draft"       // toggles pull request Number between draft (Draft=true) and ready for review (Draft=false)
	ForgeOpPREdit        = "pr_edit"        // updates pull request Number's Title, Body, and/or Labels
	ForgeOpAttach        = "attach"         // makes Paths, files of the node, readable to an agent on a clone; replies with what to tell it
	ForgeOpAttachText    = "attach_text"    // is attach for little text files only, which goes on no branch
)

// How a pr_merge or stack_merge merges.
const (
	ForgeMergeCommit = "merge"
	ForgeMergeSquash = "squash"
	ForgeMergeRebase = "rebase"
)

// Failed reports whether a forge check or run's conclusion is a failure.
func Failed(conclusion string) bool {
	switch strings.ToLower(conclusion) {
	case "failure", "error", "cancelled", "timed_out", "action_required", "startup_failure":
		return true
	}
	return false
}

// Same reports whether a and b are equal messages: proto.Equal, typed, for
// a signal's equality, and a message is itself without a look at its fields.
func Same[T proto.Message](a, b T) bool {
	return proto.Message(a) == proto.Message(b) || proto.Equal(a, b)
}

// Equal reports whether a and b hold equal messages, in order.
func Equal[T proto.Message](a, b []T) bool { return slices.EqualFunc(a, b, Same[T]) }

// Time is t as a message carries it: nil for the zero time, so that an
// unset time reads back as zero through TimeOf.
func Time(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// TimeOf is a message's time as Go's: the zero time for none.
func TimeOf(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// Kinds of a Device.
const (
	DeviceADB = "adb" // an Android device or emulator, through adb
)

// DeviceDetached is the state of a device lent that is no longer attached
// to its node.
const DeviceDetached = "detached"

// States of a Lease.
const (
	LeaseHeld         = "held"
	LeaseDetached     = "detached"     // its device is not attached to its node, for now
	LeaseReconnecting = "reconnecting" // its device's node cannot be reached, for now
	LeaseReturned     = "returned"
)

// Ref names a device across the mesh: "node/kind/serial".
func (d *Device) Ref() string { return DeviceRef(d.GetNodeId(), d.GetKind(), d.GetSerial()) }

// DeviceRef is the ref of the device of kind and serial on node.
func DeviceRef(node, kind, serial string) string { return node + "/" + kind + "/" + serial }

// MatchDevice finds the device of devices name names: by its ref, its
// node's name and its serial ("node/serial"), its serial, or its name.
// nodeName names a node by its ID.
func MatchDevice(devices []*Device, nodeName func(id string) string, name string) (*Device, error) {
	var found []*Device
	for _, d := range devices {
		switch {
		case d.Ref() == name:
			return d, nil
		case name == nodeName(d.GetNodeId())+"/"+d.GetSerial(), name == d.GetSerial(), strings.EqualFold(name, d.GetName()):
			found = append(found, d)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return nil, fmt.Errorf("no device %q", name)
	}
	var names []string
	for _, d := range found {
		names = append(names, nodeName(d.GetNodeId())+"/"+d.GetSerial())
	}
	return nil, fmt.Errorf("%q could be %s", name, strings.Join(names, " or "))
}

// ParseDeviceRef splits a ref into its node, kind and serial.
func ParseDeviceRef(ref string) (node, kind, serial string, err error) {
	parts := strings.SplitN(ref, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", fmt.Errorf("%q is not a device, as node/kind/serial", ref)
	}
	return parts[0], parts[1], parts[2], nil
}
