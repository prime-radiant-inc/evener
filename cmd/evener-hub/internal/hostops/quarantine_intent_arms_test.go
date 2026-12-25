package hostops

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// The quarantine artifact arms: every malformed intent, epoch sidecar and
// custody file a boot can find beside its store is refused with its own
// sentinel, never served past. Each row starts from artifacts a boot accepts
// and bends one of them, so the refusal can only come from the bent part; the
// happy recovery paths live in quarantine_test.go.

// refusalRow names one bent artifact and the sentinel Open must refuse the
// boot with.
type refusalRow struct {
	name    string
	bend    artifactSeed
	wantErr error
}

// runRefusalRows proves Open accepts the artifacts accepted seeds, then asserts
// it refuses them once each row has bent them; served names the artifact family
// in the refusal message.
func runRefusalRows(t *testing.T, accepted artifactSeed, cases []refusalRow, served string) {
	t.Helper()
	open := func(t *testing.T, seeds ...artifactSeed) error {
		t.Helper()
		path := StorePath(t.TempDir())
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir store dir: %v", err)
		}
		for _, seed := range seeds {
			seed(t, path)
		}
		_, err := Open(path, RetentionPolicy{})
		return err
	}
	t.Run("the artifacts as written open", func(t *testing.T) {
		t.Parallel()
		if err := open(t, accepted); err != nil {
			t.Fatalf("Open = %v, want the artifacts every row bends to be accepted", err)
		}
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := open(t, accepted, tc.bend)
			if err == nil {
				t.Fatalf("Open served a store %s", served)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Open error = %v, want errors.Is(%v)", err, tc.wantErr)
			}
		})
	}
}

// refusalStamp is the boot timestamp every seeded quarantine carries.
const refusalStamp = "20260926T000000.000000000Z"

func refusalAsidePath(path string) string   { return quarantineAsidePath(path, refusalStamp) }
func refusalCustodyPath(path string) string { return quarantineCustodyPath(path, refusalStamp) }

// seedCompletedQuarantine leaves the custody and aside files of a finished
// quarantine whose replacement store is gone: the boot rebuilds from them.
func seedCompletedQuarantine(t *testing.T, path string) {
	t.Helper()
	writeArtifactFile(t, refusalCustodyPath(path), validCustodyBody(t, path, nil), 0o600)
	writeArtifactFile(t, refusalAsidePath(path), []byte("corrupt bytes"), 0o600)
}

// seedPendingQuarantine is a completed quarantine whose intent was not cleared.
func seedPendingQuarantine(t *testing.T, path string) {
	t.Helper()
	seedStaleIntent(t, path, refusalStamp, true)
}

// bentCustody rewrites the custody file with one part changed.
func bentCustody(mutate func(map[string]any)) artifactSeed {
	return func(t *testing.T, path string) {
		t.Helper()
		writeArtifactFile(t, refusalCustodyPath(path), validCustodyBody(t, path, mutate), 0o600)
	}
}

// bentIntent rewrites the intent with one part changed.
func bentIntent(mutate func(path string, body map[string]any)) artifactSeed {
	return func(t *testing.T, path string) {
		t.Helper()
		body := validIntentBody(t, path, refusalStamp, func(m map[string]any) { mutate(path, m) })
		writeArtifactFile(t, quarantineIntentPath(path), body, 0o600)
	}
}

// seedDirectory puts a directory where an artifact belongs.
func seedDirectory(derive func(path string) string) artifactSeed {
	return func(t *testing.T, path string) {
		t.Helper()
		if err := os.RemoveAll(derive(path)); err != nil {
			t.Fatalf("remove artifact: %v", err)
		}
		if err := os.Mkdir(derive(path), 0o700); err != nil {
			t.Fatalf("mkdir artifact: %v", err)
		}
	}
}

// widenMode makes an artifact readable beyond its owner.
func widenMode(derive func(path string) string) artifactSeed {
	return func(t *testing.T, path string) {
		t.Helper()
		if err := os.Chmod(derive(path), 0o644); err != nil {
			t.Fatalf("chmod artifact: %v", err)
		}
	}
}

// writeArtifactFile writes body with exactly mode: os.WriteFile applies the
// process umask, so the mode is forced afterwards.
func writeArtifactFile(t *testing.T, dest string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(dest, body, mode); err != nil {
		t.Fatalf("write %s: %v", dest, err)
	}
	if err := os.Chmod(dest, mode); err != nil {
		t.Fatalf("chmod %s, %04o: %v", dest, mode, err)
	}
}

// TestQuarantineIntentArmsRefuseTheBoot covers readQuarantineIntent's refusal
// arms: an intent that is not the record the writing boot emits is incomplete
// custody, and the boot refuses over it rather than guessing what it was doing.
func TestQuarantineIntentArmsRefuseTheBoot(t *testing.T) {
	t.Parallel()
	cases := []refusalRow{
		{
			name:    "a directory where the intent belongs",
			bend:    seedDirectory(quarantineIntentPath),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent readable beyond its owner",
			bend:    widenMode(quarantineIntentPath),
			wantErr: ErrStoreReadableBeyondOwner,
		},
		{
			name:    "intent bytes that are not valid UTF-8",
			bend:    seedArtifactDeferred(quarantineIntentPath, []byte("{\"corruptFile\": \"\xff\xfe\"}")),
			wantErr: ErrStoreCorrupt,
		},
		{
			name: "an intent naming a key twice",
			bend: func(t *testing.T, path string) {
				body := validIntentBody(t, path, refusalStamp, nil)
				body = append(body[:len(body)-1], []byte(`,"quarantineEpoch":2}`)...)
				writeArtifactFile(t, quarantineIntentPath(path), body, 0o600)
			},
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent that does not decode",
			bend:    seedArtifactDeferred(quarantineIntentPath, []byte("{")),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent carrying a key the writer never emits",
			bend:    bentIntent(func(_ string, m map[string]any) { m["extra"] = 1 }),
			wantErr: ErrStoreCorrupt,
		},
		{
			name: "an intent carrying trailing data",
			bend: func(t *testing.T, path string) {
				body := append(validIntentBody(t, path, refusalStamp, nil), []byte(" {}")...)
				writeArtifactFile(t, quarantineIntentPath(path), body, 0o600)
			},
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent naming another store's corrupt file",
			bend:    bentIntent(func(path string, m map[string]any) { m["corruptFile"] = path + ".elsewhere" }),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent carrying no boot timestamp",
			bend:    bentIntent(func(_ string, m map[string]any) { m["quarantinedAt"] = "0001-01-01T00:00:00Z" }),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an intent carrying no quarantine epoch",
			bend:    bentIntent(func(_ string, m map[string]any) { m["quarantineEpoch"] = 0 }),
			wantErr: ErrStoreCorrupt,
		},
		{
			name: "an intent whose aside is not this store's",
			bend: bentIntent(func(path string, m map[string]any) {
				m["asideFile"] = filepath.Join(filepath.Dir(path), "elsewhere-quarantined-x")
			}),
			wantErr: ErrStoreCorrupt,
		},
		{
			name: "an intent whose aside stamp climbs out of the directory",
			bend: bentIntent(func(path string, m map[string]any) {
				m["asideFile"] = quarantineAsidePath(path, "climb/out")
			}),
			wantErr: ErrStoreCorrupt,
		},
		{
			name: "an intent whose custody does not match its aside stamp",
			bend: func(t *testing.T, path string) {
				// The custody it names is a complete one, from another quarantine.
				const other = "20250926T000000.000000000Z"
				writeArtifactFile(t, quarantineCustodyPath(path, other), validCustodyBody(t, path, nil), 0o600)
				writeArtifactFile(t, quarantineAsidePath(path, other), []byte("corrupt bytes"), 0o600)
				bentIntent(func(path string, m map[string]any) {
					m["custodyFile"] = quarantineCustodyPath(path, other)
				})(t, path)
			},
			wantErr: ErrStoreCorrupt,
		},
	}
	runRefusalRows(t, seedPendingQuarantine, cases, "beside a malformed quarantine intent")
}

// TestQuarantineEpochSidecarArmsRefuseTheBoot covers readQuarantineEpochFile's
// refusal arms: a sidecar that is not the counter's own schema is refused, so
// a hand-edited or swapped file cannot move the counter the cursors pin.
func TestQuarantineEpochSidecarArmsRefuseTheBoot(t *testing.T) {
	t.Parallel()
	seedSidecar := func(body string) artifactSeed {
		return seedArtifactDeferred(quarantineEpochPath, []byte(body))
	}
	cases := []refusalRow{
		{
			name:    "a directory where the sidecar belongs",
			bend:    seedDirectory(quarantineEpochPath),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar readable beyond its owner",
			bend:    widenMode(quarantineEpochPath),
			wantErr: ErrStoreReadableBeyondOwner,
		},
		{
			name:    "sidecar bytes that are not valid UTF-8",
			bend:    seedSidecar("{\"quarantineEpoch\":\xff}"),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar that does not decode",
			bend:    seedSidecar("{"),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar carrying a key the writer never emits",
			bend:    seedSidecar(`{"quarantineEpoch":1,"extra":2}`),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar carrying trailing data",
			bend:    seedSidecar(`{"quarantineEpoch":1} {}`),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar carrying a zero quarantine epoch",
			bend:    seedSidecar(`{"quarantineEpoch":0}`),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a sidecar carrying no quarantine epoch",
			bend:    seedSidecar(`{}`),
			wantErr: ErrStoreCorrupt,
		},
	}
	runRefusalRows(t, seedSidecar(`{"quarantineEpoch":1}`), cases, "beside a malformed quarantine epoch sidecar")
}

// TestQuarantineCustodyArmsRefuseTheBoot covers readCustodyFile and
// assembleCustody's refusal arms over a custody file the scan finds beside the
// store: the boot never leans on a custody snapshot it cannot account for.
func TestQuarantineCustodyArmsRefuseTheBoot(t *testing.T) {
	t.Parallel()
	entry := func(m map[string]any, list string) map[string]any {
		return m[list].([]any)[0].(map[string]any)
	}
	add := func(m map[string]any, list string, added map[string]any) {
		m[list] = append(m[list].([]any), added)
	}
	ownershipOnly := func(id, host string) map[string]any {
		return map[string]any{
			"quarantineRecordId": id, "host": host, "kind": "restart",
			"clientOperationId": "op-" + host, "generation": 2, "highWaterMark": 2, "incarnationId": "inc-" + host,
		}
	}
	cases := []refusalRow{
		{
			name: "a custody file with no timestamp in its name",
			bend: func(t *testing.T, path string) {
				writeArtifactFile(t, path+".custody-.json", validCustodyBody(t, path, nil), 0o600)
			},
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a directory where the custody file belongs",
			bend:    seedDirectory(refusalCustodyPath),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a custody file readable beyond its owner",
			bend:    widenMode(refusalCustodyPath),
			wantErr: ErrStoreReadableBeyondOwner,
		},
		{
			name:    "a custody file that does not decode",
			bend:    seedArtifactDeferred(refusalCustodyPath, []byte("{")),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "custody bytes that are not valid UTF-8",
			bend: func(t *testing.T, path string) {
				// A decoder would replace the byte and accept the entry.
				body := bytes.Replace(validCustodyBody(t, path, nil), []byte("inc-hB"), []byte("inc-\xff"), 1)
				writeArtifactFile(t, refusalCustodyPath(path), body, 0o600)
			},
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a custody file naming the quarantined file of another store",
			bend:    bentCustody(func(m map[string]any) { m["quarantinedFile"] = "/elsewhere/operations.json" }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a custody file carrying only six of the seven keys",
			bend: bentCustody(func(m map[string]any) {
				// Without a fence the custody is whole apart from the key itself.
				const above = "00000000000000000010"
				m["ownership"] = []any{ownershipOnly(above, "hB")}
				m["recordIds"] = []any{map[string]any{"recordId": above, "host": "hB"}}
				delete(m, "fences")
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a custody file carrying a key the writer never emits",
			bend:    bentCustody(func(m map[string]any) { m["extra"] = 1 }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a custody file carrying no quarantine epoch",
			bend:    bentCustody(func(m map[string]any) { m["quarantineEpoch"] = 0 }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a custody file carrying no timestamp",
			bend:    bentCustody(func(m map[string]any) { m["custodiedAt"] = "0001-01-01T00:00:00Z" }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "an ownership entry carrying no quarantine record id",
			bend:    bentCustody(func(m map[string]any) { entry(m, "ownership")["quarantineRecordId"] = "" }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "two ownership entries sharing one quarantine record id",
			bend: bentCustody(func(m map[string]any) {
				second := maps.Clone(entry(m, "ownership"))
				second["host"] = "hC"
				add(m, "ownership", second)
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "one host carrying two ownership entries",
			bend: bentCustody(func(m map[string]any) {
				second := maps.Clone(entry(m, "ownership"))
				second["quarantineRecordId"] = "00000000000000000008"
				add(m, "ownership", second)
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "an ownership entry carrying generation zero",
			bend:    bentCustody(func(m map[string]any) { entry(m, "ownership")["generation"] = 0 }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "an ownership entry whose high-water mark sits below its generation",
			bend:    bentCustody(func(m map[string]any) { entry(m, "ownership")["highWaterMark"] = 2 }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a recordIds row with no record and no host",
			bend: bentCustody(func(m map[string]any) {
				add(m, "recordIds", map[string]any{"recordId": "", "host": ""})
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a recordIds row naming an id twice",
			bend: bentCustody(func(m map[string]any) {
				add(m, "recordIds", maps.Clone(entry(m, "recordIds")))
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a recordIds row that is not an imported record",
			bend: bentCustody(func(m map[string]any) {
				add(m, "recordIds", map[string]any{"recordId": "00000000000000000005", "host": "hC"})
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a fence carrying a kind outside the record set",
			bend:    bentCustody(func(m map[string]any) { entry(m, "fences")["kind"] = "nonsense" }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name:    "a fence carrying no record id",
			bend:    bentCustody(func(m map[string]any) { entry(m, "fences")["recordId"] = "" }),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "two fences sharing one record id",
			bend: bentCustody(func(m map[string]any) {
				add(m, "fences", maps.Clone(entry(m, "fences")))
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a fence naming a host with no ownership entry",
			bend: bentCustody(func(m map[string]any) {
				const above = "00000000000000000010"
				entry(m, "fences")["host"] = "hZ"
				entry(m, "recordIds")["host"] = "hZ"
				entry(m, "ownership")["quarantineRecordId"] = above
				add(m, "recordIds", map[string]any{"recordId": above, "host": "hB"})
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "a fence import sitting above the pre-quarantine high-water mark",
			bend: bentCustody(func(m map[string]any) {
				const above = "00000000000000000011"
				entry(m, "fences")["recordId"] = above
				entry(m, "ownership")["quarantineRecordId"] = above
				entry(m, "recordIds")["recordId"] = above
			}),
			wantErr: ErrQuarantineIncomplete,
		},
		{
			name: "an ownership-only import sitting at the pre-quarantine high-water mark",
			bend: bentCustody(func(m map[string]any) {
				const below = "00000000000000000005"
				add(m, "ownership", ownershipOnly(below, "hC"))
				add(m, "recordIds", map[string]any{"recordId": below, "host": "hC"})
			}),
			wantErr: ErrQuarantineIncomplete,
		},
	}
	runRefusalRows(t, seedCompletedQuarantine, cases, "beside a malformed custody file")
}

// TestQuarantineAsideArmsRefuseTheBoot covers the aside-file arms of the scan:
// §4's rule that an aside file with no complete custody fails startup, never
// serves, plus the kind and mode rules every artifact beside the store carries.
func TestQuarantineAsideArmsRefuseTheBoot(t *testing.T) {
	t.Parallel()
	cases := []refusalRow{
		{
			name: "an aside file with no timestamp in its name",
			bend: func(t *testing.T, path string) {
				writeArtifactFile(t, path+quarantineAsideInfix, []byte("bytes"), 0o600)
			},
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "a directory where the aside file belongs",
			bend:    seedDirectory(refusalAsidePath),
			wantErr: ErrStoreCorrupt,
		},
		{
			name:    "an aside file readable beyond its owner",
			bend:    widenMode(refusalAsidePath),
			wantErr: ErrStoreReadableBeyondOwner,
		},
		{
			name: "an aside file with no custody to account for it",
			bend: func(t *testing.T, path string) {
				if err := os.Remove(refusalCustodyPath(path)); err != nil {
					t.Fatalf("remove custody: %v", err)
				}
			},
			wantErr: ErrQuarantineIncomplete,
		},
	}
	runRefusalRows(t, seedCompletedQuarantine, cases, "beside a malformed quarantine aside")
}

// TestQuarantineSignalOfNilStore pins the nil-receiver arm: a nil handle has no
// quarantine to report, and the accessor says so instead of panicking.
func TestQuarantineSignalOfNilStore(t *testing.T) {
	t.Parallel()
	var store *Store
	if signal := store.Quarantine(); signal != nil {
		t.Fatalf("(*Store)(nil).Quarantine() = %+v, want nil", signal)
	}
}
