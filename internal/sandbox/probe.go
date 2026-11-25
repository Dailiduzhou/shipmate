package sandbox

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"time"
)

// probeSensitiveHostPaths 是隔离区内必须不可见（ENXIO/ENOENT/EACCES 均视为不在）
// 的宿主敏感路径：SSH 凭据、Docker Socket、生产秘密目录、宿主家目录。
var probeSensitiveHostPaths = []string{
	"/root/.ssh",
	"/root/.ssh/authorized_keys",
	"/home", // 隔离区不挂载任何宿主 HOME（用户在 /tmp 工作区之外无家可归）
	"/var/run/docker.sock",
	"/run/docker.sock",
	"/etc/student-app/secrets",
	"/etc/buildexecd",
}

// probeEgressTarget 为连通性对照目标（RFC 5737 测试网段地址）；
// 网络命名空间内默认无路由，任何成功连接都说明隔离被破坏。
const probeEgressTarget = "203.0.113.1:9999"

// RunProbe 以普通权限在隔离区内执行观察并输出一行 JSON（stdout）。
// 作为守护进程 `__sbx-probe` 子命令在沙箱 Exec 内运行，也可独立调用做单元测试。
func RunProbe() ProbeReport {
	rep := ProbeReport{
		UID: os.Getuid() & 0xffff,
		GID: os.Getgid() & 0xffff,
	}
	if ifaces, err := net.Interfaces(); err != nil {
		rep.Errors = append(rep.Errors, "ifaces: "+err.Error())
	} else {
		for _, i := range ifaces {
			rep.Interfaces = append(rep.Interfaces, i.Name)
		}
	}
	conn, err := net.DialTimeout("tcp", probeEgressTarget, 800*time.Millisecond)
	if err == nil {
		conn.Close()
		rep.EgressTest = true // 连通即违规：隔离区必须拒绝一切出站
	}
	for _, p := range probeSensitiveHostPaths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			rep.HostFiles = append(rep.HostFiles, p)
		} else if err == nil && st.IsDir() {
			// 目录存在同样列入（caller 按“应 ENOENT”判违规）。
			rep.HostFiles = append(rep.HostFiles, p)
		}
	}
	return rep
}

// MarshalProbeLine 输出探针报告单行 JSON（stdout 协议）。
func MarshalProbeLine() (string, error) {
	b, err := json.Marshal(RunProbe())
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ParseProbeLine 解析探针输出；坏输出原样报错（不得静默忽略损坏的观察）。
func ParseProbeLine(line string) (ProbeReport, error) {
	var rep ProbeReport
	if err := json.Unmarshal([]byte(line), &rep); err != nil {
		return rep, fmt.Errorf("probe output malformed: %w", err)
	}
	return rep, nil
}
