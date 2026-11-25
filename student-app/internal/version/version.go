// Package version 持有编译期 `-ldflags -X` 注入的构建身份信息。
// /version 响应只来源于这些注入变量，运行期严禁回显环境变量。
package version

import "strings"

// 三个变量均由 CI 注入：
//
//	-ldflags "-X github.com/shipmate-demo/student-app/internal/version.appID=student-app \
//	          -X github.com/shipmate-demo/student-app/internal/version.sourceSHA=<github.sha> \
//	          -X github.com/shipmate-demo/student-app/internal/version.buildID=<github.run_id>"
//
// 本地裸 go build / go test 保留安全默认值（dev），保证二进制始终可运行。
var (
	appID     = "student-app"
	sourceSHA = "dev"
	buildID   = "dev"
)

// Info 是构建身份的不可变快照。
type Info struct {
	AppID     string `json:"app_id"`
	SourceSHA string `json:"source_sha"`
	BuildID   string `json:"build_id"`
}

// Current 返回当前二进制的构建身份。
func Current() Info {
	return Info{
		AppID:     strings.TrimSpace(appID),
		SourceSHA: strings.TrimSpace(sourceSHA),
		BuildID:   strings.TrimSpace(buildID),
	}
}
