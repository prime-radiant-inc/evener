// Package hits counts how often marked places of the product ran. Only a
// program built by dstbuild -undo -marks has marks; they stand at what the
// patch changed.
package hits

import "sync/atomic"

// Most is the number of places that can be marked.
const Most = 512

// The counters belong to the whole run, not to one simulated process.
var counts [Most]atomic.Uint32

// At counts a place.
func At(place int) { counts[place].Add(1) }

// Yes counts a place inside a condition and changes nothing about it.
func Yes(place int) bool {
	At(place)
	return true
}

// All returns how often each place ran that ran at all.
func All() map[int]int {
	var all map[int]int
	for i := range counts {
		if n := counts[i].Load(); n > 0 {
			if all == nil {
				all = map[int]int{}
			}
			all[i] = int(n)
		}
	}
	return all
}
