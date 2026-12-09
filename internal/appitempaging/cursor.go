package appitempaging

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

const (
	CursorVersion         uint8 = 1
	maxCursorEncodedBytes       = 1 << 20
)

type CursorIdentity struct {
	ThreadRef         string
	Incarnation       string
	ProjectionVersion uint16
}

type transcriptItemCursorV1 struct {
	Version           uint8                      `json:"version"`
	ThreadRef         string                     `json:"thread_ref"`
	Incarnation       string                     `json:"incarnation"`
	ProjectionVersion uint16                     `json:"projection_version"`
	Before            appwire.ThreadItemPosition `json:"before"`
}

// EncodeCursor creates the canonical opaque cursor representation. Identity
// values are fences, not client-visible transcript data, and are validated
// before they are encoded.
func EncodeCursor(identity CursorIdentity, before appwire.ThreadItemPosition) (string, error) {
	if !validIdentity(identity) {
		return "", appwire.TranscriptItemCursorStale()
	}
	return EncodeCursorEnvelope("", transcriptItemCursorV1{
		Version:           CursorVersion,
		ThreadRef:         identity.ThreadRef,
		Incarnation:       identity.Incarnation,
		ProjectionVersion: identity.ProjectionVersion,
		Before:            before,
	})
}

// DecodeCursor validates the cursor's complete identity fence. The caller
// remains responsible for checking that the decoded boundary is not future and
// is reconstructible in its current source index.
func DecodeCursor(encoded string, want CursorIdentity) (appwire.ThreadItemPosition, error) {
	cursor, err := decodeCursor(encoded)
	if err != nil || !validIdentity(want) || cursor.ThreadRef != want.ThreadRef || cursor.Incarnation != want.Incarnation || cursor.ProjectionVersion != want.ProjectionVersion {
		return appwire.ThreadItemPosition{}, appwire.TranscriptItemCursorStale()
	}
	return cursor.Before, nil
}

// DecodeCursorForRef validates a self-contained item cursor against the ref it
// was minted for and returns its exclusive boundary and incarnation. The
// caller compares the incarnation to the serving snapshot before using the
// boundary.
func DecodeCursorForRef(encoded, threadRef string) (appwire.ThreadItemPosition, string, error) {
	cursor, err := decodeCursor(encoded)
	if err != nil || cursor.ThreadRef != threadRef {
		return appwire.ThreadItemPosition{}, "", appwire.TranscriptItemCursorStale()
	}
	return cursor.Before, cursor.Incarnation, nil
}

// RebaseCursor preserves a valid cursor's identity while replacing its
// exclusive boundary. It is used when a source has already validated a
// continuation position and must not expose its internal representation.
func RebaseCursor(encoded string, before appwire.ThreadItemPosition) (string, error) {
	cursor, err := decodeCursor(encoded)
	if err != nil {
		return "", appwire.TranscriptItemCursorStale()
	}
	return EncodeCursor(CursorIdentity{
		ThreadRef:         cursor.ThreadRef,
		Incarnation:       cursor.Incarnation,
		ProjectionVersion: cursor.ProjectionVersion,
	}, before)
}

// EncodeCursorEnvelope wraps value in the opaque cursor envelope: an
// optional kind prefix plus unpadded base64url over its JSON form, capped at
// maxCursorEncodedBytes. A value the envelope cannot round-trip is never
// minted; every failure is the stale-cursor error.
func EncodeCursorEnvelope(prefix string, value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", appwire.TranscriptItemCursorStale()
	}
	if base64.RawURLEncoding.EncodedLen(len(raw)) > maxCursorEncodedBytes {
		return "", appwire.TranscriptItemCursorStale()
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeCursorEnvelope reverses EncodeCursorEnvelope for one cursor kind.
// It rejects cursors that are empty, oversized, unprefixed, malformed
// base64, invalid UTF-8 on the wire, non-strict JSON (unknown fields), or
// carrying trailing values, always with the stale-cursor error; the caller
// keeps its own kind's field validation.
func DecodeCursorEnvelope(prefix, encoded string, into any) error {
	if encoded == "" || len(encoded) > maxCursorEncodedBytes || !strings.HasPrefix(encoded, prefix) {
		return appwire.TranscriptItemCursorStale()
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded[len(prefix):])
	if err != nil || !utf8.Valid(raw) {
		return appwire.TranscriptItemCursorStale()
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return appwire.TranscriptItemCursorStale()
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return appwire.TranscriptItemCursorStale()
	}
	return nil
}

func decodeCursor(encoded string) (transcriptItemCursorV1, error) {
	var cursor transcriptItemCursorV1
	if err := DecodeCursorEnvelope("", encoded, &cursor); err != nil {
		return transcriptItemCursorV1{}, err
	}
	if cursor.Version != CursorVersion || !validIdentity(CursorIdentity{
		ThreadRef:         cursor.ThreadRef,
		Incarnation:       cursor.Incarnation,
		ProjectionVersion: cursor.ProjectionVersion,
	}) {
		return transcriptItemCursorV1{}, appwire.TranscriptItemCursorStale()
	}
	return cursor, nil
}

func validIdentity(identity CursorIdentity) bool {
	return utf8.ValidString(identity.ThreadRef) && utf8.ValidString(identity.Incarnation) && strings.TrimSpace(identity.ThreadRef) != "" && strings.TrimSpace(identity.Incarnation) != "" && identity.ProjectionVersion != 0
}

// ApplyBefore spends a thread/turns/list request's Before when it comes with a
// cursor: it rebases the cursor onto that boundary, keeping the cursor's
// identity fence, and clears Before so nothing downstream applies it twice.
// Without Before, or without a cursor to rebase, the params pass through
// unchanged; a cursorless Before is the source's to take (Boundary).
func ApplyBefore(params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListParams, error) {
	if params.Before == nil || params.Cursor == "" {
		return params, nil
	}
	cursor, err := RebaseCursor(params.Cursor, *params.Before)
	if err != nil {
		return params, err
	}
	params.Cursor = cursor
	params.Before = nil
	return params, nil
}

// Boundary is where a thread/turns/list request's page ends: its cursor's
// boundary, checked against the identity the source pages under, or, with no
// cursor, its Before position taken under that identity (the thread's
// current one). No client fence is needed for the latter: the page's response
// names its snapshot, so a client paging a thread that was reset since its
// read sees another incarnation and discards the page, and a boundary that
// names no transcript item is stale like any other.
func Boundary(params appwire.ThreadTurnsListParams, identity CursorIdentity) (appwire.ThreadItemPosition, error) {
	if params.Cursor == "" && params.Before != nil {
		return *params.Before, nil
	}
	return DecodeCursor(params.Cursor, identity)
}
