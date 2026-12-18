package acpinstall

// codex-acp runs on the operator's Node, so the catalog ships the connector
// tarball alone; the agent and runtime stay the operator's.
func openCodex(id, goos, goarch string) []artifact {
	switch goos + "/" + goarch {
	case "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64":
	default:
		return nil
	}
	if id != "codex" {
		return nil
	}
	const adapter = "2.12.1"
	return []artifact{{
		name: "codex-acp", version: adapter,
		url:    "https://registry.npmjs.org/@agentclientprotocol/codex-acp/-/codex-acp-" + adapter + ".tgz",
		sha256: "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce",
		member: "package/dist/index.js", format: "tgz",
	}}
}
