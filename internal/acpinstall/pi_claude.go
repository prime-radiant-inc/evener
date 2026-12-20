package acpinstall

// pi-acp ships as Atrium's single release ZIP on every supported platform and
// runs on the operator's Node, so the catalog ships the connector alone; the
// agent and runtime stay the operator's.
func piClaude(id, goos, goarch string) []artifact {
	sum := map[string]string{
		"linux/amd64":  "493595c4caef6dfb5d20f187ae96f887188262a281b0db95bb794d1977ddaf02",
		"linux/arm64":  "b695145e2ef07bb8ff9ce8aa9277e5538ff834a6c625fc4b5710116ded228abf",
		"darwin/amd64": "3ecfe12daa3171bc9a2dbdb07b616ac053e360aa548f69c61f051b8450d9078b",
		"darwin/arm64": "68064a101b35cb4b671861270909435c083fdcd35701043394d6e376b192b482",
	}[goos+"/"+goarch]
	if sum == "" {
		return nil
	}
	arch := goarch
	if arch == "amd64" {
		arch = "x64"
	}
	platform := goos + "-" + arch
	switch id {
	case "pi":
		return []artifact{{
			name: "pi-acp", version: "0.1.23",
			url:    "https://github.com/atrium-cloud/pi-acp/releases/download/v0.1.23/pi-acp.zip",
			sha256: "fa6cb4db168a0f850f8416b2a13de9d0969aa1811f4ab6018cc21f26546889ef",
			member: "pi-acp", format: "zip", replaceOnly: true,
		}}
	case "claude":
		ext, format := ".tar.gz", "tgz"
		if goos == "darwin" {
			ext, format = ".zip", "zip"
		}
		url := "https://github.com/agentclientprotocol/claude-agent-acp/releases/download/v0.113.0/claude-agent-acp-" + platform + ext
		return []artifact{{name: "claude-agent-acp", version: "0.113.0", url: url, sha256: sum, member: "claude-agent-acp", format: format}}
	}
	return nil
}
