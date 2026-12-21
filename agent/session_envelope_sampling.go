package agent

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// EnvelopeSampling is every Session read the daemon's AUTHORITATIVE event
// consumer performs, and the only ones it may perform.
//
// The daemon uses this interface for the root envelope's pre-bridge seed and for
// checkpoint/legacy sampling (server/thread_envelope.go's facetsByEvent,
// implemented by cmd/evener's liveThreadEnvelopeSource). Typed task and goal
// carriers do not sample through it: they patch root/descendant cached state
// inside CommitProjection. Sampling still runs ON THE DRAIN GOROUTINE, inside
// the same call that is consuming the session's event stream.
// Explicit pending-ask pages also use PendingAskSnapshot, outside projection
// locks, without widening the authoritative consumer's permitted lock set.
//
// THE RULE, and it is a deadlock rule rather than a style one:
//
//	A method on this interface may take Session.mu, then executionFrontierMu.
//	It may take no other lock that lives in package agent.
//
// Since the feed became lossless, an emitter whose buffer is full WAITS
// (session_events.go's sendEvent). Four locks are held across live emits today
// on purpose — responseSideEffectsMu around a tool call's side-effect bundle,
// queueEventsMu around a queue mutation and its announcement, queuePersistMu
// around the snapshot-then-write, and subagent.mu around a delegate handoff. If
// a sample taken here blocks on one of them, the consumer stops draining, the
// buffer fills, and the emitter blocks holding that same lock. Neither side can
// move, and because the blocked send holds eventsMu.RLock the session can no
// longer even be CLOSED (Close needs eventsMu.Lock).
//
// Session.mu's WRITE lock is safe by construction rather than
// by convention: the emit path re-acquires it (emit -> activeCausalProvenance),
// so agent code cannot hold it across an emit without self-deadlocking on the
// first execution. session_emit_lock_guard_test.go pins that. Its READ lock
// carries no such guarantee — a read-lock holder reaches emit's read lock as a
// second reader, which parks only while a writer is pending — so read-lock
// holders must not emit: a read lock is a leaf that touches only guarded fields,
// takes nothing else, and never emits. TestSessionReadLockIsALeaf pins it. No
// other lock in
// this package has anything equivalent. The frontier leaf is the other allowed
// lock: its recorded listener never takes Session.mu and releases the leaf
// before emitting. A sampler taking mu then the leaf cannot cycle with it.
// LatestExecutionTurnID projects the atomic pair read by LatestExecutionFrontier;
// the descendant route uses that pair accessor outside all server/projection locks
// and is covered by the same forbidden-lock proof without widening this interface.
//
// WHY THIS IS A NAMED INTERFACE and not just *Session. The rule constrains a
// call graph inside agent, but the person who breaks it is adding an envelope
// seed/checkpoint facet in server/ and cmd/evener/, where none of the above is
// visible. Typing the daemon's window as this interface means a new sampled
// value cannot be added without adding a method HERE — in the file that states
// the rule, next to
// session_envelope_sampling_test.go, which proves it for every method the
// interface declares. A type assertion back to *Session still escapes it; what
// that costs is that escaping becomes a written decision instead of an omission.
//
// The cb1k audit established the other half of the picture: the locks the
// consumer reaches OUTSIDE agent (jobstore's, the transcript writer's, the task
// and goal stores') cannot be held across an emit at all, because those packages
// invoke no caller-supplied callback under them. So constraining this surface
// closes the direction that was left open.
type EnvelopeSampling interface {
	LatestExecutionTurnID() string
	// ContextStatus returns the context pair from one shared history snapshot
	// and one profile/measurement snapshot, not a globally atomic session
	// instant.
	ContextStatus() (ContextMetrics, float64)
	DetailedStatus() DetailedStatus
	ClientMutationProjection() (appwire.QueueState, []appwire.PendingMutation)
	// ClientMutationProjectionSnapshot returns the queue and pending-input view
	// with the mutation-store revision it was read at, from one committed snapshot.
	ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64)
	ConversationProvenance() *appwire.ConversationProvenanceState
	PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState)
	// AwaitingAnswerState reports a pause on a free-form human answer and the
	// execution turn ID that paused it, sampled atomically under Session.mu only.
	AwaitingAnswerState() (bool, string)
	TasksWithError() ([]task.Task, error)
	GoalStatus() (status string, iterations int, ok bool)
	WorkMillisSnapshot() int64
	CumulativeUsageSnapshot() llm.Usage
	ActiveTurnStartedAtMillis() int64
	FailedToolCallsSnapshot() (count int, measured bool)
	RestingFailure() *appwire.ThreadFailure
	PendingEscalations() []events.SandboxEscalationRequestedData
	ReasoningEffort() string
	VisionModel() string
	Profile() *provider.Profile
	Meta() schema.SessionMeta
}

var _ EnvelopeSampling = (*Session)(nil)
