package watch

import (
	"slices"
	"testing"
)

type registryKey struct {
	Session string
	Target  string
}

func TestRegistryZeroValueReady(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	if got := reg.Len(); got != 0 {
		t.Fatalf("zero Len() = %d, want 0", got)
	}
	if got := reg.Get(registryKey{Session: "s1", Target: "job_1"}); got != "" {
		t.Fatalf("zero Get(missing) = %q, want empty", got)
	}
	for value := range reg.Values() {
		t.Fatalf("zero Values() yielded %q", value)
	}
	for key, value := range reg.All() {
		t.Fatalf("zero All() yielded %v -> %q", key, value)
	}
	for value := range reg.Detached() {
		t.Fatalf("zero Detached() yielded %q", value)
	}
	if reg.IsDetached("x") {
		t.Fatal("zero registry reports a value detached")
	}
	if got := reg.LenDetached(); got != 0 {
		t.Fatalf("zero LenDetached() = %d, want 0", got)
	}
}

func TestRegistryPutGetRemoveReplace(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, *string]
	firstKey := registryKey{Session: "s1", Target: "job_1"}
	secondKey := registryKey{Session: "s1", Target: "job_2"}
	if got := reg.Get(firstKey); got != nil {
		t.Fatalf("Get on empty registry = %v, want nil", got)
	}
	first := new(string)
	second := new(string)
	reg.Put(firstKey, first)
	reg.Put(secondKey, second)
	if got := reg.Get(firstKey); got != first {
		t.Fatalf("Get(first) = %p, want first value", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
	replacement := new(string)
	reg.Put(firstKey, replacement)
	if got := reg.Get(firstKey); got != replacement {
		t.Fatalf("Get(first) after replace = %p, want replacement", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() after replace = %d, want 2", got)
	}
	reg.Remove(firstKey)
	if got := reg.Get(firstKey); got != nil {
		t.Fatal("removed value is still registered")
	}
	if got := reg.Len(); got != 1 {
		t.Fatalf("Len() after remove = %d, want 1", got)
	}
	reg.Remove(firstKey)
	if got := reg.Len(); got != 1 {
		t.Fatalf("second Remove(first) changed Len() to %d, want 1", got)
	}
	var values []*string
	for value := range reg.Values() {
		values = append(values, value)
	}
	if len(values) != 1 || values[0] != second {
		t.Fatalf("Values() = %v, want [second]", values)
	}
	entries := map[registryKey]*string{}
	for key, value := range reg.All() {
		entries[key] = value
	}
	if len(entries) != 1 || entries[secondKey] != second {
		t.Fatalf("All() = %v, want {%v: second}", entries, secondKey)
	}
}

func TestRegistryValuesAndAllFollowLiveState(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	key := registryKey{Session: "s1", Target: "job_1"}
	reg.Put(key, "value")
	var values []string
	for value := range reg.Values() {
		values = append(values, value)
	}
	if !slices.Equal(values, []string{"value"}) {
		t.Fatalf("Values() = %v, want [value]", values)
	}
	entries := map[registryKey]string{}
	for entryKey, entryValue := range reg.All() {
		entries[entryKey] = entryValue
	}
	if len(entries) != 1 || entries[key] != "value" {
		t.Fatalf("All() = %v, want %v -> value", entries, key)
	}
	reg.Put(key, "updated")
	values = values[:0]
	for value := range reg.Values() {
		values = append(values, value)
	}
	if !slices.Equal(values, []string{"updated"}) {
		t.Fatalf("Values() after replace = %v, want [updated]", values)
	}
	entries = map[registryKey]string{}
	for entryKey, entryValue := range reg.All() {
		entries[entryKey] = entryValue
	}
	if len(entries) != 1 || entries[key] != "updated" {
		t.Fatalf("All() after replace = %v, want %v -> updated", entries, key)
	}
}

func TestRegistryDetachedSet(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	first, second := "first", "second"
	if got := reg.LenDetached(); got != 0 {
		t.Fatalf("empty LenDetached() = %d, want 0", got)
	}
	if reg.IsDetached(first) {
		t.Fatal("empty registry reports first detached")
	}
	reg.MarkDetached(first)
	reg.MarkDetached(second)
	reg.MarkDetached(first)
	if got := reg.LenDetached(); got != 2 {
		t.Fatalf("LenDetached() = %d, want 2", got)
	}
	if !reg.IsDetached(first) || !reg.IsDetached(second) {
		t.Fatal("marked values are not detached")
	}
	detached := map[string]bool{}
	for value := range reg.Detached() {
		detached[value] = true
	}
	if len(detached) != 2 || !detached[first] || !detached[second] {
		t.Fatalf("Detached() = %v, want first and second", detached)
	}
	reg.UnmarkDetached(first)
	if reg.IsDetached(first) {
		t.Fatal("unmarked value is still detached")
	}
	if got := reg.LenDetached(); got != 1 {
		t.Fatalf("LenDetached() after unmark = %d, want 1", got)
	}
	detached = map[string]bool{}
	for value := range reg.Detached() {
		detached[value] = true
	}
	if len(detached) != 1 || !detached[second] {
		t.Fatalf("Detached() after unmark = %v, want [second]", detached)
	}
	reg.UnmarkDetached(first)
	if got := reg.LenDetached(); got != 1 {
		t.Fatalf("second UnmarkDetached() changed LenDetached() to %d, want 1", got)
	}
}
