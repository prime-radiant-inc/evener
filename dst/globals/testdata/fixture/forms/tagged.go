//go:build fixturetag

package forms

var tagged = []string{"only with the tag"}

func mutateTagged()                        { tagged[0] = "changed" }
func snapshotTagged(put func(string, any)) { put("tagged", tagged) }
