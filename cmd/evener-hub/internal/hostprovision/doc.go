// Package hostprovision holds the pure configuration logic the hub uses to
// inventory and merge a host's settings: providers.toml digests and merges,
// portable launch.toml field filtering, and the user files under the config
// root (mcp.json, skills/, commands/).
//
// Everything here works on paths and values a caller supplies. The package
// performs no RPCs, holds no locks, and never reads credentials, so the same
// code can run on a controller and on an attached host and produce matching
// digests.
package hostprovision

const (
	// MaxSkillFileBytes bounds one file inside a skill.
	MaxSkillFileBytes = 512 << 10
	// MaxSkillTotalBytes bounds the sum of file contents in one skill.
	MaxSkillTotalBytes = 4 << 20
	// MaxSkillFiles bounds the number of files in one skill.
	MaxSkillFiles = 256
	// MaxSkillDepth bounds path components in a skill-relative file path.
	MaxSkillDepth = 8
	// MaxCommandFileBytes bounds one user command file.
	MaxCommandFileBytes = 512 << 10
	// MaxApplyConfigBytes bounds one applyConfig request payload.
	MaxApplyConfigBytes = 16 << 20
	// SkillBatchTargetBytes is the content budget one applyConfig batch of
	// skills aims for. It stays below MaxApplyConfigBytes so base64 and JSON
	// framing overhead cannot push a batch over the wire bound.
	SkillBatchTargetBytes = 12 << 20
)
