package acpinstall

// Antigravity's official CLI installer publishes per-platform SHA512 manifests.
// The static Linux releases work without a host-specific libc interpreter.
func antigravity(id, goos, goarch string) []artifact {
	if id != "antigravity" {
		return nil
	}
	const version = "1.5.24"
	const base = "https://storage.googleapis.com/antigravity-public/antigravity-cli/" + version + "-5270640559783936/"
	var path, digest string
	switch goos + "/" + goarch {
	case "linux/amd64":
		path, digest = "linux-x64-musl/cli_linux_x64_musl.tar.gz", "bf82fad6046865369f35deefa88ab495a9dcce15ece18aa6052524a3413f1c82"
	case "linux/arm64":
		path, digest = "linux-arm-musl/cli_linux_arm64_musl.tar.gz", "8e7544c22c1d2f48dddc4ea8a29d5ee6372d034fd65fe598c7e22960e398cd40"
	case "darwin/amd64":
		path, digest = "darwin-x64/cli_mac_x64.tar.gz", "0ae614d6af70ae34e240d3dc28d408c8a2bada7e6f093d10062bf4334de177d0"
	case "darwin/arm64":
		path, digest = "darwin-arm/cli_mac_arm64.tar.gz", "a0b8efcf888738fb0abc9d6f011a9c105e8b301d45f9132717e712741414b0ab"
	default:
		return nil
	}
	return []artifact{{name: "agy", version: version, url: base + path, sha256: digest, member: "antigravity", format: "tgz"}}
}
