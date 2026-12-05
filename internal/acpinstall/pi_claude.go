package acpinstall

import (
	"context"
	"os"
	"path"
	"path/filepath"
)

// pi-acp's published tarball imports these runtime packages. The upstream
// v0.0.35 package-lock pins their versions; no package manager runs on the host.
var piAdapterPackages = [][3]string{
	{"pi-acp", "0.0.35", "c80baacb62975ab906a92063246eddfcfaa15d7b6bf7fe235a1ec40c8f3f709e"},
	{"@agentclientprotocol/sdk", "0.26.0", "f2e9b596d275246cc6a7e9951c8e4d757ab38dfaf2fdfb14867c2c76c0cfdf93"},
	{"cross-spawn", "7.0.6", "188c320cdc413adfec03098fda72af7a9b02152ba13d3a8f87f172d93ced38ea"},
	{"isexe", "2.0.0", "47cfe872e088e28c53b736fef305324b57cc1cfc9f72a9b0f769f92731cb8359"},
	{"path-key", "3.1.1", "4b8999acb914830edcd3c5b8fec632b32c6bc759ac3edc86336f5a9e08ba7b92"},
	{"shebang-command", "2.0.0", "9acba5bd18a51e9cdf5898380e4df63f803e1844def64ae1a46f88cff86d556e"},
	{"shebang-regex", "3.0.0", "fedbabaa6db26c6be0183f82777dfa852d59a62f8885de93bd32ebc28758958f"},
	{"which", "2.0.2", "a13adf5fddeb769655edce551e81fbb11904b9c9be76d95e41da8c4c499d4edc"},
	{"zod", "3.25.76", "9e1f1a05f0dd0c1dab64ee91ceb9bf55cd44d35368c70edda80a2fdc70a88377"},
}

func piPackage(p [3]string) artifact {
	return artifact{name: p[0], version: p[1], url: "https://registry.npmjs.org/" + p[0] + "/-/" + path.Base(p[0]) + "-" + p[1] + ".tgz", sha256: p[2], member: "package/", format: "tgz-tree"}
}

func installLockedPi(ctx context.Context, bin string) error {
	for _, p := range piAdapterPackages {
		a := piPackage(p)
		archive := filepath.Join(filepath.Dir(filepath.Dir(bin)), a.sha256)
		if err := download(ctx, a, archive); err != nil {
			return err
		}
		if err := extract(archive, filepath.Join(bin, "node_modules", a.name), a); err != nil {
			return err
		}
	}
	const launch = "#!/bin/sh\nexec \"${0%/*}/node\" \"${0%/*}/node_modules/pi-acp/dist/index.js\" \"$@\"\n"
	return os.WriteFile(filepath.Join(bin, "pi-acp"), []byte(launch), 0700)
}

func piClaude(id, goos, goarch string) []artifact {
	sums, ok := map[string][2]string{
		"linux/amd64":  {"494e498f47d74d21f40b3386f6a5e921a3d49531a169cab55bbdaca0ea1fe25a", "493595c4caef6dfb5d20f187ae96f887188262a281b0db95bb794d1977ddaf02"},
		"linux/arm64":  {"042d20ae885ee4f3b102815f3280b962c377b2e9fb44de4037908cc530eae4d4", "b695145e2ef07bb8ff9ce8aa9277e5538ff834a6c625fc4b5710116ded228abf"},
		"darwin/amd64": {"adb918b845625f184d8bea408d55eacaf21aa87238793c0f5b4f3b9737bce62b", "3ecfe12daa3171bc9a2dbdb07b616ac053e360aa548f69c61f051b8450d9078b"},
		"darwin/arm64": {"d5f70e3c0cf7398eac239fd0261ee074d98b7ba7f6b43fe3617f052ed5b79d06", "68064a101b35cb4b671861270909435c083fdcd35701043394d6e376b192b482"},
	}[goos+"/"+goarch]
	if !ok {
		return nil
	}
	arch := goarch
	if arch == "amd64" {
		arch = "x64"
	}
	platform := goos + "-" + arch
	switch id {
	case "pi":
		a := piPackage(piAdapterPackages[0])
		a.format = "npm-lock"
		return []artifact{a, {name: "pi", version: "0.85.1", url: "https://github.com/earendil-works/pi/releases/download/v0.85.1/pi-" + platform + ".tar.gz", sha256: sums[0], member: "pi/", format: "tgz-tree"}, openCodex("codex", goos, goarch)[2]}
	case "claude":
		ext, format := ".tar.gz", "tgz"
		if goos == "darwin" {
			ext, format = ".zip", "zip"
		}
		url := "https://github.com/agentclientprotocol/claude-agent-acp/releases/download/v0.113.0/claude-agent-acp-" + platform + ext
		return []artifact{{name: "claude-agent-acp", version: "0.113.0", url: url, sha256: sums[1], member: "claude-agent-acp", format: format}, {name: "claude", version: "2.1.331", url: url, sha256: sums[1], member: "claude", format: format}}
	}
	return nil
}
