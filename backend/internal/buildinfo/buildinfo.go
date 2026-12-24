package buildinfo

// 这些变量通过 go build -ldflags 注入。
// 直接 go run 时保留 unknown；Makefile 和 Docker 默认注入 dev，发布时显式传入版本。
var (
	Version   = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
}

func Current() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		BuildTime: BuildTime,
	}
}
