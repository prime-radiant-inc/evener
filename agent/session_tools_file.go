package agent

import (
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/skill"
	"strings"
)

// registerFileTools registers read_file, write_file and edit_file at the
// session's registration point, binding each handler to the session's read
// guard and advertised bundled files.
func registerFileTools(reg *tool.Registry, deps *toolDeps) error {
	return filetool.RegisterCore(reg, deps.register, filetool.Core{
		Tracker:               deps.fileToolTracker(),
		AdvertisedBundledFile: deps.advertisedBundledFile,
	})
}

// fileToolTracker is the session's read-before-write guard as the file
// tools' tracker.
func (d *toolDeps) fileToolTracker() filetool.Tracker {
	return fileToolTrackerFrom(d.readGuard)
}

// readAdvertisedBundledFile returns one raw embedded file under a bundled
// skill directory the launch prompt advertised to this session. It uses the
// prompt's own skill filter, so a read_file-only delegate can read what the
// prompt told it to read and nothing the session was not offered.
func (s *Session) readAdvertisedBundledFile(source string) ([]byte, bool) {
	embeddedPath, ok := strings.CutPrefix(source, skill.BundledSourcePrefix)
	if !ok || embeddedPath == "" {
		return nil, false
	}
	for _, descriptor := range s.skills.ModelEntries() {
		if !descriptor.Bundled {
			continue
		}
		dirName, ok := strings.CutPrefix(descriptor.Meta.Dir, skill.BundledSourcePrefix)
		if !ok || dirName == "" || !strings.HasPrefix(embeddedPath, dirName+"/") {
			continue
		}
		if !s.skillAvailableToSession(descriptor.CatalogName) || skill.IsAutoDisclosedGuideSkill(descriptor) {
			return nil, false
		}
		data, _, err := skill.ReadBundledFile(descriptor, embeddedPath)
		if err != nil {
			return nil, false
		}
		return data, true
	}
	return nil, false
}
