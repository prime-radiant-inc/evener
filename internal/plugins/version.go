package plugins

// computeVersion prefers the manifest version, then the plugin source ref,
// then a short commit or tree ID. The display version can stay the same
// across different revisions.
func computeVersion(pluginJSONVer, declaredVer, commitSHA string) string {
	if pluginJSONVer != "" {
		return pluginJSONVer
	}
	if declaredVer != "" {
		return declaredVer
	}
	if commitSHA != "" {
		if len(commitSHA) > 12 {
			return commitSHA[:12]
		}
		return commitSHA
	}
	return "unknown"
}
