package sandbox

import (
	"context"
	"os"
	"testing"
	"time"
)

// 联调用例：直连真实 KCI 桥验证 Create/Exec/ObservePolicy 全链路。
// 默认跳过；设置 KCI_LIVE=1 与 KCI_TOKEN（桥令牌）后运行：
//
//	KCI_LIVE=1 KCI_BASE_URL=http://<bridge-host>:8080 KCI_TOKEN=... go test ./internal/sandbox -run TestKCILiveRoundtrip -v
//
// 依赖外部已部署的桥（BaseURL）与已建好的模板，故不入默认门禁。
func TestKCILiveRoundtrip(t *testing.T) {
	if os.Getenv("KCI_LIVE") != "1" {
		t.Skip("live test disabled")
	}
	store, err := NewSnapshotStore(t.TempDir(), DefaultArchiveLimits())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	token := os.Getenv("KCI_TOKEN")
	if token == "" {
		t.Fatalf("KCI_TOKEN required")
	}
	baseURL := os.Getenv("KCI_BASE_URL")
	if baseURL == "" {
		t.Fatalf("KCI_BASE_URL required (for example http://<bridge-host>:8080)")
	}
	prov, err := NewKCIProvider(KCIConfig{
		BaseURL:           baseURL,
		APIToken:          token,
		TemplateAllowlist: []string{"13763f74-c8c9-4975-acf5-1fedbc9a5f08"},
		SandboxHome:       "/home/dev",
		SandboxUID:        1000,
		EgressPolicy:      "allowed-by-design",
	}, store)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	ctx := context.Background()
	inst, err := prov.Create(ctx, SandboxSpec{SessionID: "live-1", Template: "13763f74-c8c9-4975-acf5-1fedbc9a5f08", TTL: 10 * time.Minute})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _, _ = prov.Destroy(ctx, inst.ID()) }()
	t.Logf("instance=%s", inst.ID())

	res, err := inst.Exec(ctx, []string{"id"}, DefaultExecBudget())
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	t.Logf("exec stdout=%q exit=%d", string(res.Stdout), res.ExitCode)

	obs, err := inst.ObservePolicy(ctx)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	t.Logf("uid=%d gid=%d egress=%q docker_absent=%v violations=%v", obs.UID, obs.GID, obs.NetworkEgress, obs.DockerSocketAbsent, obs.Violations)
}
