package acpinstall

// OpenCode's baseline x64 build avoids requiring AVX2. Its Linux build
// and the upstream Node distribution both use the host's glibc loader.
func openCodex(id, goos, goarch string) []artifact {
	var opencodeSum, codexSum string
	switch goos + "/" + goarch {
	case "darwin/amd64":
		opencodeSum = "5f08d3f7d7555fdef8025f57aef89c5bc2448460827d4e225f815a308ce6976b"
		codexSum = "10a0972a1535206305e7b0ce2b096ddb4253542b4ac1599265b2d0c0898d278a"
	case "darwin/arm64":
		opencodeSum = "c0be3f34dde2fdcb31b25120f303c6ed5b69b828f16e5e0fbecff21a882adda1"
		codexSum = "bd121f8abd6b28b3fc476da04a348e25a83e89eda19d39107f68f8e966053092"
	case "linux/amd64":
		opencodeSum = "8443113b3f3dfebf8b0fa91c4377e5519a62b9231732d9344a5df001e4a852b3"
		codexSum = "a2342a8f7f68f088be30620ccfe9cb84162c93a6b56177855961cda3ed6be392"
	case "linux/arm64":
		opencodeSum = "5b68c1f4c5e75b4134e664cc8f36d634d64208d4fcfe5bcf3b48bab699c2dbac"
		codexSum = "0b99526c185a4425fe96a2214fb7b6a6a7f7c1471883b7afbebe97e15e83e79e"
	default:
		return nil
	}
	arch, triple := "arm64", "aarch64"
	if goarch == "amd64" {
		arch, triple = "x64", "x86_64"
	}
	const github = "https://github.com/"
	switch id {
	case "opencode":
		const version = "1.19.6"
		if arch == "x64" {
			arch += "-baseline"
		}
		ext, format := ".tar.gz", "tgz"
		if goos == "darwin" {
			ext, format = ".zip", "zip"
		}
		url := github + "anomalyco/opencode/releases/download/v" + version + "/opencode-" + goos + "-" + arch + ext
		return []artifact{{name: "opencode", version: version, url: url, sha256: opencodeSum, member: "opencode", format: format}}
	case "codex":
		const adapter, runtime = "2.12.1", "0.172.0"
		if goos == "darwin" {
			triple += "-apple-darwin"
		} else {
			triple += "-unknown-linux-musl"
		}
		bin := "codex-" + triple
		return []artifact{
			{name: "codex-acp", version: adapter, url: "https://registry.npmjs.org/@agentclientprotocol/codex-acp/-/codex-acp-" + adapter + ".tgz", sha256: "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce", member: "package/dist/index.js", format: "tgz"},
			{name: "codex", version: runtime, url: github + "openai/codex/releases/download/rust-v" + runtime + "/" + bin + ".tar.gz", sha256: codexSum, member: bin, format: "tgz"},
			nodeArtifact(goos, arch),
		}
	}
	return nil
}

func nodeArtifact(goos, arch string) artifact {
	const node = "22.23.3"
	nodeSum := map[string]string{
		"darwin/x64":   "8a677b0219178efd6eb0e475457c4afb452b521a92f6e67845a73bd85727f2a8",
		"darwin/arm64": "23b25245dcfb9af7262f8ff142e9e2e0af025368117329e7a7458a51e5922f53",
		"linux/x64":    "1084aa36196bba4c3a5e69a1ee388a6e4ff729dad09445fbcd434b28fe3c24af",
		"linux/arm64":  "5ced2d48d1d7198739b7f86804de0171aefb6823b684b12341d3321afc3cb0b2",
	}[goos+"/"+arch]
	nodeRelease := "node-v" + node + "-" + goos + "-" + arch
	return artifact{name: "node", version: node, url: "https://nodejs.org/dist/v" + node + "/" + nodeRelease + ".tar.gz", sha256: nodeSum, member: nodeRelease + "/bin/node", format: "tgz"}
}
