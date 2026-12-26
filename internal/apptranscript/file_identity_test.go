package apptranscript

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// mockFileInfo implements os.FileInfo for testing FileIdentity and FileChangeIdentity.
type mockFileInfo struct {
	sys any
}

func (m mockFileInfo) Name() string       { return "test" }
func (m mockFileInfo) Size() int64        { return 0 }
func (m mockFileInfo) Mode() os.FileMode  { return 0o644 }
func (m mockFileInfo) ModTime() time.Time { return time.Time{} }
func (m mockFileInfo) IsDir() bool        { return false }
func (m mockFileInfo) Sys() any           { return m.sys }

func TestInstallReadObserverForTestingObserveAndRestore(t *testing.T) {
	var observed []ReadStats
	restore := InstallReadObserverForTesting(func(stats ReadStats) {
		observed = append(observed, stats)
	})

	observeIndexRead(ReadStats{usageScans: 7})
	if len(observed) != 1 || observed[0].usageScans != 7 {
		t.Fatalf("observed = %+v, want one 7-scan report", observed)
	}

	restore()
	observeIndexRead(ReadStats{usageScans: 9})
	if len(observed) != 1 {
		t.Fatalf("observer remained installed after restore: %+v", observed)
	}
}

func TestReflectedUintNonIntKind(t *testing.T) {
	v := reflect.ValueOf("string")
	if got := reflectedUint(v); got != 0 {
		t.Fatalf("reflectedUint on string should return 0, got %d", got)
	}
	v2 := reflect.ValueOf(3.14)
	if got := reflectedUint(v2); got != 0 {
		t.Fatalf("reflectedUint on float should return 0, got %d", got)
	}
}

func TestFileIdentityNilInfo(t *testing.T) {
	if got := FileIdentity(nil); got != "" {
		t.Fatalf("FileIdentity(nil) should return empty, got %q", got)
	}
}

func TestFileIdentityNoSys(t *testing.T) {
	info := mockFileInfo{sys: nil}
	if got := FileIdentity(info); got != "" {
		t.Fatalf("FileIdentity with nil Sys should return empty, got %q", got)
	}
}

func TestFileIdentityNonStructSys(t *testing.T) {
	info := mockFileInfo{sys: "not a struct"}
	if got := FileIdentity(info); got != "" {
		t.Fatalf("FileIdentity with non-struct Sys should return empty, got %q", got)
	}
}

func TestFileIdentityWindowsStruct(t *testing.T) {
	type winStat struct {
		VolumeSerialNumber uint64
		FileIndexHigh      uint64
		FileIndexLow       uint64
	}
	info := mockFileInfo{sys: winStat{VolumeSerialNumber: 42, FileIndexHigh: 7, FileIndexLow: 3}}
	got := FileIdentity(info)
	if !strings.HasPrefix(got, "volume:") {
		t.Fatalf("expected 'volume:' prefix for Windows file identity, got %q", got)
	}
}

func TestFileIdentityWindowsShortNames(t *testing.T) {
	type winStat struct {
		vol   uint64
		idxhi uint64
		idxlo uint64
	}
	info := mockFileInfo{sys: winStat{vol: 99, idxhi: 1, idxlo: 2}}
	got := FileIdentity(info)
	if !strings.HasPrefix(got, "volume:99:") {
		t.Fatalf("expected 'volume:99:' prefix for Windows short names, got %q", got)
	}
}

func TestFileIdentityDevIno(t *testing.T) {
	type unixStat struct {
		Dev uint64
		Ino uint64
	}
	info := mockFileInfo{sys: unixStat{Dev: 10, Ino: 20}}
	got := FileIdentity(info)
	want := "dev:10:ino:20"
	if got != want {
		t.Fatalf("FileIdentity with Dev/Ino = %q, want %q", got, want)
	}
}

func TestFileIdentityNonIntField(t *testing.T) {
	type weirdStat struct {
		Dev string // wrong kind
		Ino uint64
	}
	info := mockFileInfo{sys: weirdStat{Dev: "not-a-number", Ino: 20}}
	got := FileIdentity(info)
	// Dev field is a string so field("Dev") returns false; should fall through
	if got != "" {
		t.Fatalf("FileIdentity with non-int Dev should return empty, got %q", got)
	}
}

func TestFileIdentityNoMatchingFields(t *testing.T) {
	type emptyStat struct {
		Foo string
	}
	info := mockFileInfo{sys: emptyStat{Foo: "bar"}}
	got := FileIdentity(info)
	if got != "" {
		t.Fatalf("FileIdentity with no matching fields should return empty, got %q", got)
	}
}

func TestFileChangeIdentityNilInfo(t *testing.T) {
	if got := FileChangeIdentity(nil); got != "" {
		t.Fatalf("FileChangeIdentity(nil) should return empty, got %q", got)
	}
}

func TestFileChangeIdentityNoSys(t *testing.T) {
	info := mockFileInfo{sys: nil}
	if got := FileChangeIdentity(info); got != "" {
		t.Fatalf("FileChangeIdentity with nil Sys should return empty, got %q", got)
	}
}

func TestFileChangeIdentityNonStructSys(t *testing.T) {
	info := mockFileInfo{sys: "not a struct"}
	if got := FileChangeIdentity(info); got != "" {
		t.Fatalf("FileChangeIdentity with non-struct Sys should return empty, got %q", got)
	}
}

func TestFileChangeIdentityWindowsHighLow(t *testing.T) {
	type winStat struct {
		ChangeTimeHigh uint64
		ChangeTimeLow  uint64
	}
	info := mockFileInfo{sys: winStat{ChangeTimeHigh: 5, ChangeTimeLow: 10}}
	got := FileChangeIdentity(info)
	if !strings.HasPrefix(got, "ChangeTime:") {
		t.Fatalf("expected 'ChangeTime:' prefix for Windows change identity, got %q", got)
	}
}

// TestFileChangeIdentityHighDateTime covers the HighDateTime/LowDateTime
// struct path in reflectedTimeIdentity.
func TestFileChangeIdentityHighDateTime(t *testing.T) {
	type winTimespec struct {
		HighDateTime int64
		LowDateTime  int64
	}
	// The Ctime/ChangeTime field name is "ChangeTime" on Windows, but the code
	// also checks "Ctime". Let's test HighDateTime/LowDateTime via a field
	// named "ChangeTime" that is a struct with HighDateTime/LowDateTime.
	type winStat struct {
		ChangeTime winTimespec
	}
	info := mockFileInfo{sys: winStat{ChangeTime: winTimespec{HighDateTime: 100, LowDateTime: 200}}}
	got := FileChangeIdentity(info)
	if !strings.HasPrefix(got, "ChangeTime:") {
		t.Fatalf("expected 'ChangeTime:' prefix for Windows HighDateTime, got %q", got)
	}
	if !strings.Contains(got, "100") || !strings.Contains(got, "200") {
		t.Fatalf("expected HighDateTime/LowDateTime values in %q", got)
	}
}

func TestFileChangeIdentityCTime(t *testing.T) {
	type unixStat struct {
		Ctime struct {
			Sec  int64
			Nsec int64
		}
	}
	info := mockFileInfo{sys: unixStat{Ctime: struct {
		Sec  int64
		Nsec int64
	}{Sec: 42, Nsec: 99}}}
	got := FileChangeIdentity(info)
	if !strings.HasPrefix(got, "Ctime:") {
		t.Fatalf("expected 'Ctime:' prefix, got %q", got)
	}
}

func TestReflectedTimeIdentityNilValue(t *testing.T) {
	if got := reflectedTimeIdentity(reflect.Value{}); got != "" {
		t.Fatalf("reflectedTimeIdentity on invalid value should return empty, got %q", got)
	}
}

func TestReflectedTimeIdentityInt(t *testing.T) {
	v := reflect.ValueOf(int64(12345))
	if got := reflectedTimeIdentity(v); got != "12345" {
		t.Fatalf("reflectedTimeIdentity on int64 12345 should return '12345', got %q", got)
	}
}

func TestReflectedTimeIdentityUint(t *testing.T) {
	v := reflect.ValueOf(uint64(42))
	if got := reflectedTimeIdentity(v); got != "42" {
		t.Fatalf("reflectedTimeIdentity on uint 42 should return '42', got %q", got)
	}
}

func TestReflectedTimeIdentityStructWithSecNsec(t *testing.T) {
	type timespec struct {
		Sec  int64
		Nsec int64
	}
	v := reflect.ValueOf(timespec{Sec: 100, Nsec: 200})
	if got := reflectedTimeIdentity(v); got != "100:200" {
		t.Fatalf("reflectedTimeIdentity on struct with Sec/Nsec should return '100:200', got %q", got)
	}
}

func TestReflectedTimeIdentityStructWithTvSec(t *testing.T) {
	type timespec struct {
		Tv_sec  int64
		Tv_nsec int64
	}
	v := reflect.ValueOf(timespec{Tv_sec: 300, Tv_nsec: 400})
	if got := reflectedTimeIdentity(v); got != "300:400" {
		t.Fatalf("reflectedTimeIdentity on struct with Tv_sec/Tv_nsec should return '300:400', got %q", got)
	}
}

func TestReflectedTimeIdentityStringKindReturnsEmpty(t *testing.T) {
	v := reflect.ValueOf("hello")
	if got := reflectedTimeIdentity(v); got != "" {
		t.Fatalf("reflectedTimeIdentity on string should return empty, got %q", got)
	}
}

func TestReflectedTimeIdentityStructWithoutMatchingFields(t *testing.T) {
	type other struct {
		Foo int64
		Bar int64
	}
	v := reflect.ValueOf(other{Foo: 1, Bar: 2})
	if got := reflectedTimeIdentity(v); got != "" {
		t.Fatalf("reflectedTimeIdentity on struct without matching fields should return empty, got %q", got)
	}
}

func TestReflectedTimeIdentityHighDateTimeStruct(t *testing.T) {
	type winTimespec struct {
		HighDateTime int64
		LowDateTime  int64
	}
	v := reflect.ValueOf(winTimespec{HighDateTime: 7, LowDateTime: 8})
	got := reflectedTimeIdentity(v)
	want := "7:8"
	if got != want {
		t.Fatalf("reflectedTimeIdentity on HighDateTime/LowDateTime = %q, want %q", got, want)
	}
}

func TestFileIdentity(t *testing.T) {
	type winStat struct {
		VolumeSerialNumber uint64
		FileIndexHigh      uint64
		FileIndexLow       uint64
	}
	type winShortStat struct {
		vol   uint64
		idxhi uint64
		idxlo uint64
	}
	type unixStat struct {
		Dev uint64
		Ino uint64
	}
	type weirdStat struct {
		Dev string
		Ino uint64
	}
	type emptyStat struct {
		Foo string
	}
	for _, tc := range []struct {
		name       string
		info       os.FileInfo
		want       string
		wantPrefix string
	}{
		{name: "nil_info", info: nil, want: ""},
		{name: "nil_sys", info: mockFileInfo{sys: nil}, want: ""},
		{name: "non_struct_sys", info: mockFileInfo{sys: "not a struct"}, want: ""},
		{name: "windows_struct", info: mockFileInfo{sys: winStat{VolumeSerialNumber: 42, FileIndexHigh: 7, FileIndexLow: 3}}, wantPrefix: "volume:"},
		{name: "windows_short_names", info: mockFileInfo{sys: winShortStat{vol: 99, idxhi: 1, idxlo: 2}}, wantPrefix: "volume:99:"},
		{name: "dev_ino", info: mockFileInfo{sys: unixStat{Dev: 10, Ino: 20}}, want: "dev:10:ino:20"},
		{name: "non_int_dev_field", info: mockFileInfo{sys: weirdStat{Dev: "not-a-number", Ino: 20}}, want: ""},
		{name: "no_matching_fields", info: mockFileInfo{sys: emptyStat{Foo: "bar"}}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FileIdentity(tc.info)
			if tc.wantPrefix != "" {
				if !strings.HasPrefix(got, tc.wantPrefix) {
					t.Fatalf("FileIdentity = %q, want prefix %q", got, tc.wantPrefix)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("FileIdentity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFileChangeIdentity(t *testing.T) {
	type winStat struct {
		ChangeTimeHigh uint64
		ChangeTimeLow  uint64
	}
	type winTimespec struct {
		HighDateTime int64
		LowDateTime  int64
	}
	type winDateStat struct {
		ChangeTime winTimespec
	}
	type unixStat struct {
		Ctime struct {
			Sec  int64
			Nsec int64
		}
	}
	for _, tc := range []struct {
		name         string
		info         os.FileInfo
		want         string
		wantPrefix   string
		wantContains []string
	}{
		{name: "nil_info", info: nil, want: ""},
		{name: "nil_sys", info: mockFileInfo{sys: nil}, want: ""},
		{name: "non_struct_sys", info: mockFileInfo{sys: "not a struct"}, want: ""},
		{name: "windows_high_low", info: mockFileInfo{sys: winStat{ChangeTimeHigh: 5, ChangeTimeLow: 10}}, wantPrefix: "ChangeTime:"},
		{name: "windows_high_date_time", info: mockFileInfo{sys: winDateStat{ChangeTime: winTimespec{HighDateTime: 100, LowDateTime: 200}}}, wantPrefix: "ChangeTime:", wantContains: []string{"100", "200"}},
		{name: "ctime", info: mockFileInfo{sys: unixStat{Ctime: struct {
			Sec  int64
			Nsec int64
		}{Sec: 42, Nsec: 99}}}, wantPrefix: "Ctime:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FileChangeIdentity(tc.info)
			if tc.wantPrefix != "" && !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("FileChangeIdentity = %q, want prefix %q", got, tc.wantPrefix)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("FileChangeIdentity = %q, want it to contain %q", got, want)
				}
			}
			if tc.wantPrefix == "" && got != tc.want {
				t.Fatalf("FileChangeIdentity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReflectedTimeIdentity(t *testing.T) {
	type timespec struct {
		Sec  int64
		Nsec int64
	}
	type tvTimespec struct {
		Tv_sec  int64
		Tv_nsec int64
	}
	type other struct {
		Foo int64
		Bar int64
	}
	type winTimespec struct {
		HighDateTime int64
		LowDateTime  int64
	}
	for _, tc := range []struct {
		name  string
		value reflect.Value
		want  string
	}{
		{name: "invalid_value", value: reflect.Value{}, want: ""},
		{name: "int", value: reflect.ValueOf(int64(12345)), want: "12345"},
		{name: "uint", value: reflect.ValueOf(uint64(42)), want: "42"},
		{name: "struct_sec_nsec", value: reflect.ValueOf(timespec{Sec: 100, Nsec: 200}), want: "100:200"},
		{name: "struct_tv_sec", value: reflect.ValueOf(tvTimespec{Tv_sec: 300, Tv_nsec: 400}), want: "300:400"},
		{name: "string_kind", value: reflect.ValueOf("hello"), want: ""},
		{name: "struct_without_matching_fields", value: reflect.ValueOf(other{Foo: 1, Bar: 2}), want: ""},
		{name: "high_date_time_struct", value: reflect.ValueOf(winTimespec{HighDateTime: 7, LowDateTime: 8}), want: "7:8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reflectedTimeIdentity(tc.value); got != tc.want {
				t.Fatalf("reflectedTimeIdentity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReflectedUint(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value reflect.Value
	}{
		{name: "string", value: reflect.ValueOf("string")},
		{name: "float", value: reflect.ValueOf(3.14)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reflectedUint(tc.value); got != 0 {
				t.Fatalf("reflectedUint on %s should return 0, got %d", tc.value.Kind(), got)
			}
		})
	}
}
