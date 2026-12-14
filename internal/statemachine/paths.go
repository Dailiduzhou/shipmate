package statemachine

import "path/filepath"

// Paths 为 Deployer 全部宿主路径（生产默认布局对齐 scripts/AGENTS.md 自举输出；
// 测试以 NewTestPaths 重定向至临时目录，不触碰真实宿主文件）。
type Paths struct {
	LockFile       string // /var/lock/student-deployer.lock（flock）
	StateDir       string // /var/lib/student-deployer
	StateFile      string
	JournalFile    string
	EventsFile     string // deploy-events.jsonl
	TimingsFile    string // timings.json
	AlertsFile     string // alerts.jsonl（独立告警外发队列）
	LastBackupFile string // backup-db.sh 写入的 last-backup.json（只读）

	HostPolicyFile  string // /etc/student-app/host-policy.json
	ProfileConfFile string // /etc/student-app/profile.conf
	ConfigDir       string // /etc/student-app/config/<revision>.yaml
	SecretsDir      string // /etc/student-app/secrets（compose 模板 secrets 挂载根）
	DBNetwork       string // student-app-db（compose 模板外部数据库网络）

	Caddyfile     string // /etc/caddy/Caddyfile
	CaddyfilePrev string // Caddyfile.prev 回滚锚点
	CaddyfileNext string // 新配置 staged 临时文件（validate 后原子替换）

	TemplateDir           string // /opt/student-app/templates
	SlotTemplate          string // compose.slot.yaml
	StatelessSlotTemplate string // compose.stateless.yaml
	MigrateTemplate       string // compose.migrate.yaml
	CaddyTemplate         string // Caddyfile.tmpl

	BackupScript string // /opt/student-app/scripts/backup-db.sh（发布前快速备份门禁）

	DiskCheckRoot string // 磁盘/Inode 余量预检根目录

	// 槽位与 compose 工程名（验收可注入独立取值，生产默认保持 PRD §FR-07 命名）。
	ComposePrefix string // compose 工程名前缀（默认 "student-app-"）
	SlotPortBlue  int    // blue 槽位回环端口（默认 18080）
	SlotPortGreen int    // green 槽位回环端口（默认 18081）
}

// DefaultPaths 返回生产默认路径布局。
func DefaultPaths() Paths {
	stateDir := "/var/lib/student-deployer"
	tplDir := "/opt/student-app/templates"
	return Paths{
		LockFile:        "/var/lock/student-deployer.lock",
		StateDir:        stateDir,
		StateFile:       filepath.Join(stateDir, "state.json"),
		JournalFile:     filepath.Join(stateDir, "journal.json"),
		EventsFile:      filepath.Join(stateDir, "deploy-events.jsonl"),
		TimingsFile:     filepath.Join(stateDir, "timings.json"),
		AlertsFile:      filepath.Join(stateDir, "alerts.jsonl"),
		LastBackupFile:  filepath.Join(stateDir, "last-backup.json"),
		HostPolicyFile:  "/etc/student-app/host-policy.json",
		ProfileConfFile: "/etc/student-app/profile.conf",
		ConfigDir:       "/etc/student-app/config",
		SecretsDir:      "/etc/student-app/secrets",
		DBNetwork:       "student-app-db",
		Caddyfile:       "/etc/caddy/Caddyfile",
		CaddyfilePrev:   "/etc/caddy/Caddyfile.prev",
		CaddyfileNext:   "/etc/caddy/Caddyfile.next",

		TemplateDir:           tplDir,
		SlotTemplate:          filepath.Join(tplDir, "compose.slot.yaml"),
		StatelessSlotTemplate: filepath.Join(tplDir, "compose.stateless.yaml"),
		MigrateTemplate:       filepath.Join(tplDir, "compose.migrate.yaml"),
		CaddyTemplate:         filepath.Join(tplDir, "Caddyfile.tmpl"),

		BackupScript:  "/opt/student-app/scripts/backup-db.sh",
		DiskCheckRoot: "/",
		ComposePrefix: "student-app-",
		SlotPortBlue:  18080,
		SlotPortGreen: 18081,
	}
}

// NewTestPaths 将全部路径重定向到 root 下的测试布局（生成 Caddy 相邻 prev/next）。
func NewTestPaths(root string) Paths {
	stateDir := filepath.Join(root, "state")
	tplDir := filepath.Join(root, "templates")
	caddyDir := filepath.Join(root, "etc", "caddy")
	return Paths{
		LockFile:        filepath.Join(root, "student-deployer.lock"),
		StateDir:        stateDir,
		StateFile:       filepath.Join(stateDir, "state.json"),
		JournalFile:     filepath.Join(stateDir, "journal.json"),
		EventsFile:      filepath.Join(stateDir, "deploy-events.jsonl"),
		TimingsFile:     filepath.Join(stateDir, "timings.json"),
		AlertsFile:      filepath.Join(stateDir, "alerts.jsonl"),
		LastBackupFile:  filepath.Join(stateDir, "last-backup.json"),
		HostPolicyFile:  filepath.Join(root, "etc", "student-app", "host-policy.json"),
		ProfileConfFile: filepath.Join(root, "etc", "student-app", "profile.conf"),
		ConfigDir:       filepath.Join(root, "etc", "student-app", "config"),
		SecretsDir:      filepath.Join(root, "etc", "student-app", "secrets"),
		DBNetwork:       "student-app-db",
		Caddyfile:       filepath.Join(caddyDir, "Caddyfile"),
		CaddyfilePrev:   filepath.Join(caddyDir, "Caddyfile.prev"),
		CaddyfileNext:   filepath.Join(caddyDir, "Caddyfile.next"),

		TemplateDir:           tplDir,
		SlotTemplate:          filepath.Join(tplDir, "compose.slot.yaml"),
		StatelessSlotTemplate: filepath.Join(tplDir, "compose.stateless.yaml"),
		MigrateTemplate:       filepath.Join(tplDir, "compose.migrate.yaml"),
		CaddyTemplate:         filepath.Join(tplDir, "Caddyfile.tmpl"),

		BackupScript:  filepath.Join(root, "opt", "student-app", "scripts", "backup-db.sh"),
		DiskCheckRoot: root,
		ComposePrefix: "student-app-",
		SlotPortBlue:  18080,
		SlotPortGreen: 18081,
	}
}

func (p Paths) SlotTemplateFor(stateless bool) string {
	if !stateless {
		return p.SlotTemplate
	}
	if p.StatelessSlotTemplate == "" && p.TemplateDir != "" {
		return filepath.Join(p.TemplateDir, "compose.stateless.yaml")
	}
	return p.StatelessSlotTemplate
}

// ComposePrefixOr 返回生效的 compose 工程名前缀（空值回退生产默认）。
func (p Paths) ComposePrefixOr() string {
	if p.ComposePrefix == "" {
		return "student-app-"
	}
	return p.ComposePrefix
}

// ComposeProject 返回槽位对应的 compose 工程名。
func (p Paths) ComposeProject(slot Slot) string { return p.ComposePrefixOr() + string(slot) }

// MigratorProject 返回一次性迁移容器的 compose 工程名。
func (p Paths) MigratorProject() string { return p.ComposePrefixOr() + "migrate" }

// SlotPort 返回槽位回环端口（未配置回退生产默认 18080/18081）。
func (p Paths) SlotPort(slot Slot) int {
	switch slot {
	case SlotGreen:
		if p.SlotPortGreen > 0 {
			return p.SlotPortGreen
		}
		return 18081
	case SlotBlue:
		if p.SlotPortBlue > 0 {
			return p.SlotPortBlue
		}
		return 18080
	}
	return 0
}

// SlotFromPort 由端口反查槽位（按配置端口，未知返回 false）。
func (p Paths) SlotFromPort(port int) (Slot, bool) {
	if port == p.SlotPort(SlotBlue) {
		return SlotBlue, true
	}
	if port == p.SlotPort(SlotGreen) {
		return SlotGreen, true
	}
	return "", false
}

// SlotPortOr 返回槽位端口，空槽位回退 fallback（仅事件文本使用）。
func (p Paths) SlotPortOr(slot Slot, fallback int) int {
	if slot.Validate() == nil {
		return p.SlotPort(slot)
	}
	return fallback
}
