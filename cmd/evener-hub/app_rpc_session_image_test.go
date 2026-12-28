package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// sessionImageTestSession is a real session identifier: the file-backed branch
// resolves its working directory through the same local-route validation the
// HTTP handlers use, so a hand-written placeholder would not exercise it.
var sessionImageTestSession = identifier.MustNewSessionID()

// sessionImageTestPNG is a minimal byte string whose declared content type is
// image/png. The sha-addressed fixture stores a deliberately WRONG media type
// alongside it so a response that trusted the transcript would disagree with
// one re-derived from the bytes.
var sessionImageTestPNG = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 's', 'h', 'o', 't'}

// sessionImageTurnFixture is one tool-result image turn the transcript fixture
// appends: the bytes, the media type stored alongside them, and any sibling
// images the same turn carries.
type sessionImageTurnFixture struct {
	image           []byte
	storedMediaType string
	siblings        [][]byte
}

// seedSessionImageSession writes one session whose transcript holds a tool-result
// image (plus any extra turns), and indexes it into a fresh past index. cwd is
// the working directory the session meta records (the containment root of the
// file-backed branch).
func seedSessionImageSession(t *testing.T, cwd string, image []byte, storedMediaType string, extra ...sessionImageTurnFixture) *hubcore.PastIndex {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "projects", "session-image-0123456789")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{
		ID:        sessionImageTestSession,
		UpdatedAt: time.Now(),
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: cwd},
	}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(
		filepath.Join(project, "sessions", sessionImageTestSession+".transcript.jsonl"),
		transcript.Header{SessionID: sessionImageTestSession, ProfileID: "openai", Model: "gpt-5"},
	)
	if err != nil {
		t.Fatal(err)
	}
	for index, turn := range append([]sessionImageTurnFixture{{image: image, storedMediaType: storedMediaType}}, extra...) {
		content := make([]llm.ContentPart, 0, 1+len(turn.siblings))
		for partIndex, part := range append([][]byte{turn.image}, turn.siblings...) {
			content = append(content, llm.ContentPart{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: fmt.Sprintf("call_shot_%d_%d", index, partIndex), Name: "screenshot", Content: "captured",
					ImageData: part, ImageMediaType: turn.storedMediaType,
				},
			})
		}
		if _, err := w.Record(schema.Turn{
			Kind:    schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, ToolCallID: fmt.Sprintf("call_shot_%d", index), Content: content},
		}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	return past
}

func requestSessionImage(t *testing.T, srv *httptest.Server, params appwire.SessionImageParams) (appwire.SessionImageResponse, error) {
	t.Helper()
	return requestHubMethod[appwire.SessionImageResponse](t, srv, appwire.MethodEvenerSessionImage, params)
}

// requestHubMethod dials hub srv, initializes the connection, and issues one
// request for method, returning its typed response or the hub's refusal.
func requestHubMethod[R any](t *testing.T, srv *httptest.Server, method string, params any) (R, error) {
	t.Helper()
	rpc := dialHubRPCInitialized(t, srv)
	var resp R
	err := rpc.Request(context.Background(), method, params, &resp)
	return resp, err
}

// sessionImageErrorInfo names the typed ErrorInfo a refusal carries, the same
// spelling the controller's route maps to an HTTP status.
func sessionImageErrorInfo(t *testing.T, err error) string {
	t.Helper()
	wire, ok := wireErrorFromError(err)
	if !ok {
		t.Fatalf("error %T = %v, want appwire.WireError", err, err)
	}
	return evenerErrorInfoFromData(wire.Data)
}

// sessionImageRefusalRequester serves cwd's seeded transcript behind a test
// hub and returns a function that issues one session/image request to it.
func sessionImageRefusalRequester(t *testing.T, cwd string, image []byte) func(appwire.SessionImageParams) (appwire.SessionImageResponse, error) {
	t.Helper()
	past := seedSessionImageSession(t, cwd, image, "image/png")
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	t.Cleanup(srv.Close)
	return func(params appwire.SessionImageParams) (appwire.SessionImageResponse, error) {
		return requestSessionImage(t, srv, params)
	}
}

// The host-side evener/session/image method is the AppWire counterpart of the
// local /s/<id>/images/<sha> route: it re-scans the session transcript and
// answers the matched bytes, their re-derived media type, the byte length, and
// the lowercase hex sha256. The stored transcript media type is never trusted.
func TestHubSessionImageServesShaAddressedBytes(t *testing.T) {
	past := seedSessionImageSession(t, "", sessionImageTestPNG, "text/plain")
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	defer srv.Close()

	resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{
		SessionID: sessionImageTestSession,
		SHA:       imageSha(sessionImageTestPNG),
	})
	if err != nil {
		t.Fatalf("evener/session/image: %v", err)
	}
	if !bytes.Equal(resp.Data, sessionImageTestPNG) {
		t.Fatalf("Data = %q, want the transcript image bytes", resp.Data)
	}
	if resp.Size != int64(len(sessionImageTestPNG)) {
		t.Fatalf("Size = %d, want %d", resp.Size, len(sessionImageTestPNG))
	}
	if resp.SHA != imageSha(sessionImageTestPNG) {
		t.Fatalf("SHA = %q, want %q", resp.SHA, imageSha(sessionImageTestPNG))
	}
	if resp.MediaType != "image/png" {
		t.Fatalf("MediaType = %q, want the bytes' own image/png, not the transcript's stored text/plain", resp.MediaType)
	}
}

// The file-backed branch resolves the session's working directory from the
// host's own past index and reads relative and current-root absolute paths
// inside it, with the same containment and 8 MiB bound the local /doc/image
// route uses.
func TestHubSessionImageServesFileBackedBytes(t *testing.T) {
	cwd := t.TempDir()
	inside := filepath.Join(cwd, "shot.png")
	if err := os.WriteFile(inside, sessionImageTestPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	defer srv.Close()

	for name, path := range map[string]string{
		"relative":              "shot.png",
		"current-root absolute": inside,
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      path,
			})
			if err != nil {
				t.Fatalf("evener/session/image: %v", err)
			}
			if !bytes.Equal(resp.Data, sessionImageTestPNG) {
				t.Fatalf("Data = %q, want the file's bytes", resp.Data)
			}
			if resp.Size != int64(len(sessionImageTestPNG)) || resp.SHA != imageSha(sessionImageTestPNG) {
				t.Fatalf("Size/SHA = %d/%q, want %d/%q", resp.Size, resp.SHA, len(sessionImageTestPNG), imageSha(sessionImageTestPNG))
			}
			if resp.MediaType != "image/png" {
				t.Fatalf("MediaType = %q, want image/png", resp.MediaType)
			}
		})
	}
}

// A session whose folder is reached through a symlink still serves its images:
// the check resolves the folder and the path alike, and the open measures one
// against the other (#3188). A symlink made here, so every platform runs it,
// not only macOS with its /var link. The folder is canonical so the symlink
// made here is the only alias in play.
func TestHubSessionImageServesFromASessionFolderReachedThroughASymlink(t *testing.T) {
	folder := testfs.CanonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(folder, "shot.png"), sessionImageTestPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(t.TempDir(), "session")
	if err := os.Symlink(folder, cwd); err != nil {
		t.Skipf("symlink unsupported on this platform: %v", err)
	}
	past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	defer srv.Close()

	for name, path := range map[string]string{
		"relative":               "shot.png",
		"trusted-alias absolute": filepath.Join(cwd, "shot.png"),
		"canonical absolute":     filepath.Join(folder, "shot.png"),
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      path,
			})
			if err != nil {
				t.Fatalf("evener/session/image through a symlinked session folder: %v", err)
			}
			if !bytes.Equal(resp.Data, sessionImageTestPNG) {
				t.Fatalf("Data = %q, want the file's bytes", resp.Data)
			}
		})
	}
}

// Every refusal the contract names is typed: malformed or ambiguous request
// fields are InvalidParams, and anything the host cannot resolve — unknown
// session, missing transcript, unresolvable path or sha, unsupported media,
// an over-bound image or record — is ResourceNotFound. Nothing is guessed and
// nothing is served.
func TestHubSessionImageRefusals(t *testing.T) {
	oversize := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, outputImageMaxBytes/4+1)
	overRecord := overRecordBoundImage(t)

	t.Run("sha and path are mutually exclusive", func(t *testing.T) {
		past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			SHA:       imageSha(sessionImageTestPNG),
			Path:      "shot.png",
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
			t.Fatalf("both selectors = %q, want invalidParams", got)
		}
	})

	t.Run("one selector is required", func(t *testing.T) {
		past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{SessionID: sessionImageTestSession})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
			t.Fatalf("neither selector = %q, want invalidParams", got)
		}
	})

	t.Run("sha must be lowercase hex", func(t *testing.T) {
		past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			SHA:       strings.ToUpper(imageSha(sessionImageTestPNG)),
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
			t.Fatalf("uppercase sha = %q, want invalidParams", got)
		}
	})

	t.Run("unknown session", func(t *testing.T) {
		past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: "02wMissingSession0000000000",
			SHA:       imageSha(sessionImageTestPNG),
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("unknown session = %q, want resourceNotFound", got)
		}
	})

	t.Run("sha resolves to nothing", func(t *testing.T) {
		past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			SHA:       strings.Repeat("b", 64),
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("unknown sha = %q, want resourceNotFound", got)
		}
	})

	t.Run("escaping path is refused, not served", func(t *testing.T) {
		cwd := t.TempDir()
		outside := filepath.Join(filepath.Dir(cwd), "outside.png")
		if err := os.WriteFile(outside, sessionImageTestPNG, 0o644); err != nil {
			t.Fatal(err)
		}
		past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		for _, rel := range []string{"../outside.png", outside, "a/../../outside.png"} {
			_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      rel,
			})
			if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
				t.Fatalf("path %q = %q, want invalidParams", rel, got)
			}
		}
	})

	t.Run("missing file", func(t *testing.T) {
		past := seedSessionImageSession(t, t.TempDir(), sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			Path:      "missing.png",
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("missing file = %q, want resourceNotFound", got)
		}
	})

	t.Run("non-regular file", func(t *testing.T) {
		cwd := t.TempDir()
		if err := os.Mkdir(filepath.Join(cwd, "dir.png"), 0o755); err != nil {
			t.Fatal(err)
		}
		past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			Path:      "dir.png",
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("directory = %q, want resourceNotFound", got)
		}
	})

	t.Run("unsupported media", func(t *testing.T) {
		cwd := t.TempDir()
		if err := os.WriteFile(filepath.Join(cwd, "notes.png"), []byte("not an image"), 0o644); err != nil {
			t.Fatal(err)
		}
		past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			Path:      "notes.png",
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("unsupported media = %q, want resourceNotFound", got)
		}
	})

	t.Run("over-bound file is refused at stat time", func(t *testing.T) {
		cwd := t.TempDir()
		if err := os.WriteFile(filepath.Join(cwd, "big.png"), oversize, 0o644); err != nil {
			t.Fatal(err)
		}
		past := seedSessionImageSession(t, cwd, sessionImageTestPNG, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			Path:      "big.png",
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("over-bound file = %q, want resourceNotFound", got)
		}
	})

	t.Run("over-bound transcript image is refused", func(t *testing.T) {
		past := seedSessionImageSession(t, "", oversize, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			SHA:       imageSha(oversize),
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("over-bound transcript image = %q, want resourceNotFound", got)
		}
	})

	t.Run("over-bound transcript record is refused while scanning", func(t *testing.T) {
		past := seedSessionImageSession(t, "", overRecord, "image/png")
		srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
		defer srv.Close()
		_, err := requestSessionImage(t, srv, appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			SHA:       imageSha(overRecord),
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorResourceNotFound) {
			t.Fatalf("over-bound transcript record = %q, want resourceNotFound", got)
		}
	})
}

// Every refusal the contract names is typed: malformed or ambiguous request
// fields are InvalidParams, and anything the host cannot resolve — unknown
// session, missing transcript, unresolvable path or sha, unsupported media,
// an over-bound image or record — is ResourceNotFound. Nothing is guessed and
// nothing is served.
func TestHubSessionImageTypedRefusals(t *testing.T) {
	oversize := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, outputImageMaxBytes/4+1)
	overRecord := overRecordBoundImage(t)
	tests := []struct {
		name   string
		folder func(*testing.T) string
		image  []byte
		params appwire.SessionImageParams
		want   appwire.ErrorInfo
	}{
		{
			name:   "sha and path together are invalidParams",
			folder: func(*testing.T) string { return "" },
			image:  sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       imageSha(sessionImageTestPNG),
				Path:      "shot.png",
			},
			want: appwire.ErrorInvalidParams,
		},
		{
			name:   "no selector is invalidParams",
			folder: func(*testing.T) string { return "" },
			image:  sessionImageTestPNG,
			params: appwire.SessionImageParams{SessionID: sessionImageTestSession},
			want:   appwire.ErrorInvalidParams,
		},
		{
			name:   "uppercase sha is invalidParams",
			folder: func(*testing.T) string { return "" },
			image:  sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       strings.ToUpper(imageSha(sessionImageTestPNG)),
			},
			want: appwire.ErrorInvalidParams,
		},
		{
			name:   "unknown session is resourceNotFound",
			folder: func(*testing.T) string { return "" },
			image:  sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: "02wMissingSession0000000000",
				SHA:       imageSha(sessionImageTestPNG),
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name:   "unknown sha is resourceNotFound",
			folder: func(*testing.T) string { return "" },
			image:  sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       strings.Repeat("b", 64),
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name: "missing file is resourceNotFound",
			folder: func(t *testing.T) string {
				return t.TempDir()
			},
			image: sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      "missing.png",
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name: "directory is resourceNotFound",
			folder: func(t *testing.T) string {
				cwd := t.TempDir()
				if err := os.Mkdir(filepath.Join(cwd, "dir.png"), 0o755); err != nil {
					t.Fatal(err)
				}
				return cwd
			},
			image: sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      "dir.png",
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name: "unsupported media is resourceNotFound",
			folder: func(t *testing.T) string {
				cwd := t.TempDir()
				if err := os.WriteFile(filepath.Join(cwd, "notes.png"), []byte("not an image"), 0o644); err != nil {
					t.Fatal(err)
				}
				return cwd
			},
			image: sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      "notes.png",
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name: "over-bound file is resourceNotFound",
			folder: func(t *testing.T) string {
				cwd := t.TempDir()
				if err := os.WriteFile(filepath.Join(cwd, "big.png"), oversize, 0o644); err != nil {
					t.Fatal(err)
				}
				return cwd
			},
			image: sessionImageTestPNG,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				Path:      "big.png",
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name:   "over-bound transcript image is resourceNotFound",
			folder: func(*testing.T) string { return "" },
			image:  oversize,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       imageSha(oversize),
			},
			want: appwire.ErrorResourceNotFound,
		},
		{
			name:   "over-bound transcript record is resourceNotFound",
			folder: func(*testing.T) string { return "" },
			image:  overRecord,
			params: appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       imageSha(overRecord),
			},
			want: appwire.ErrorResourceNotFound,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := sessionImageRefusalRequester(t, tc.folder(t), tc.image)
			_, err := request(tc.params)
			if got := sessionImageErrorInfo(t, err); got != string(tc.want) {
				t.Fatalf("refusal = %q, want %s", got, tc.want)
			}
		})
	}
}

// An escaping path is refused, not served: each candidate stays under the
// session folder's containment root or is invalidParams.
func TestHubSessionImageRefusesEscapingPaths(t *testing.T) {
	cwd := t.TempDir()
	outside := filepath.Join(filepath.Dir(cwd), "outside.png")
	if err := os.WriteFile(outside, sessionImageTestPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	request := sessionImageRefusalRequester(t, cwd, sessionImageTestPNG)
	for _, rel := range []string{"../outside.png", outside, "a/../../outside.png"} {
		_, err := request(appwire.SessionImageParams{
			SessionID: sessionImageTestSession,
			Path:      rel,
		})
		if got := sessionImageErrorInfo(t, err); got != string(appwire.ErrorInvalidParams) {
			t.Fatalf("path %q = %q, want invalidParams", rel, got)
		}
	}
}

// A transcript can hold over-bound records around the one that carries the
// requested image — a huge tool result before it, or after. The bounded read
// refuses a record it cannot decode without materializing it, but ReadLine
// consumes that record whole, so the scan resumes at the next one: images
// before and after an over-bound record are still served.
func TestHubSessionImageSkipsOverBoundRecordsAroundTheMatch(t *testing.T) {
	tail := overRecordBoundImage(t)
	past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png",
		sessionImageTurnFixture{image: tail, storedMediaType: "image/png"})
	// Same fixture, with the over-bound record first and the match second.
	head := seedSessionImageSession(t, "", tail, "image/png")
	if err := appendSessionImageTurn(t, head, sessionImageTestPNG, "image/png"); err != nil {
		t.Fatal(err)
	}

	for name, index := range map[string]*hubcore.PastIndex{
		"match before the over-bound record": past,
		"match after the over-bound record":  head,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: index})
			defer srv.Close()

			resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{
				SessionID: sessionImageTestSession,
				SHA:       imageSha(sessionImageTestPNG),
			})
			if err != nil {
				t.Fatalf("evener/session/image: %v", err)
			}
			if !bytes.Equal(resp.Data, sessionImageTestPNG) {
				t.Fatalf("Data = %q, want the matched image's bytes", resp.Data)
			}
			if resp.SHA != imageSha(sessionImageTestPNG) || resp.MediaType != "image/png" {
				t.Fatalf("SHA/MediaType = %q/%q, want the matched image's own", resp.SHA, resp.MediaType)
			}
		})
	}
}

// appendSessionImageTurn adds one tool-result image turn to a session fixture's
// transcript, for tests that need an over-bound record on a particular side of
// the match.
func appendSessionImageTurn(t *testing.T, past *hubcore.PastIndex, image []byte, storedMediaType string) error {
	t.Helper()
	entry, ok := past.Find(sessionImageTestSession)
	if !ok {
		t.Fatalf("fixture session %q is not indexed", sessionImageTestSession)
	}
	w, err := transcript.OpenWriter(pastTranscriptPath(entry))
	if err != nil {
		return err
	}
	if _, err := w.Record(schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, ToolCallID: "call_tail", Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_tail", Name: "screenshot", Content: "captured",
				ImageData: image, ImageMediaType: storedMediaType,
			},
		}}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		return err
	}
	return w.Close()
}

// overRecordBoundImage builds an image whose encoded record cannot be decoded
// under the bounded scan's record bound: an under-bound fixture would reach
// DecodeEntry and exercise the image bound instead, leaving the record-level
// refusal untested.
func overRecordBoundImage(t *testing.T) []byte {
	t.Helper()
	maxRecordBytes, _ := sessionImageBounds()
	// base64 inflates by 4/3, so raw bytes past three quarters of the bound
	// encode past it; the extra bytes cover the record's own JSON overhead.
	rawLen := maxRecordBytes*3/4 + 4096
	image := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, rawLen/4+1)
	if encoded := base64.StdEncoding.EncodedLen(len(image)); encoded <= maxRecordBytes {
		t.Fatalf("fixture image of %d bytes encodes to %d, at or under the record bound %d: it would not exercise the record-level refusal", len(image), encoded, maxRecordBytes)
	}
	return image
}

// One turn can carry several images in one transcript record: the wire accepts
// up to hubcore.SendMaxImageItems of them, so a record's encoded size is the
// protocol's maximum payload, not one image's. A record past a single image's
// size must therefore still decode, and each in-bound image in it is servable.
func TestHubSessionImageServesImagesFromAMultiImageRecord(t *testing.T) {
	each := append(bytes.Clone(sessionImageTestPNG), bytes.Repeat([]byte{'x'}, 3*1024*1024-len(sessionImageTestPNG))...)
	oneImageRecord := base64.StdEncoding.EncodedLen(outputImageMaxBytes) + sessionImageRecordOverhead
	maxRecordBytes, _ := sessionImageBounds()
	if encoded := base64.StdEncoding.EncodedLen(4 * len(each)); encoded <= oneImageRecord || encoded > maxRecordBytes {
		t.Fatalf("four %d-byte images encode to %d bytes; want past a single image's record (%d) and within the record bound (%d)", len(each), encoded, oneImageRecord, maxRecordBytes)
	}
	// The earlier turn carries a different image, so the requested sha can only
	// be answered out of the multi-image record.
	past := seedSessionImageSession(t, "", sessionImageTestPNG, "image/png",
		sessionImageTurnFixture{image: each, storedMediaType: "image/png", siblings: [][]byte{each, each, each}})
	srv, _ := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: past})
	defer srv.Close()

	resp, err := requestSessionImage(t, srv, appwire.SessionImageParams{
		SessionID: sessionImageTestSession,
		SHA:       imageSha(each),
	})
	if err != nil {
		t.Fatalf("evener/session/image: %v", err)
	}
	if !bytes.Equal(resp.Data, each) {
		t.Fatalf("Data = %q, want an image out of the multi-image record", resp.Data)
	}
}
