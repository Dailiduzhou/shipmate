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

	Caddyfile     string // /etc/caddy/Caddyfile
	CaddyfilePrev string // Caddyfile.prev 回滚锚点
	CaddyfileNext string // 新配置 staged 临时文件（validate 后原子替换）

	TemplateDir     string // /opt/student-app/templates
	SlotTemplate    string // compose.slot.yaml
	MigrateTemplate string // compose.migrate.yaml
	CaddyTemplate   string // Caddyfile.tmpl

	BackupScript string // /opt/student-app/scripts/backup-db.sh（发布前快速备份门禁）

	DiskCheckRoot string // 磁盘/Inode 余量预检根目录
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
		Caddyfile:       "/etc/caddy/Caddyfile",
		CaddyfilePrev:   "/etc/caddy/Caddyfile.prev",
		CaddyfileNext:   "/etc/caddy/Caddyfile.next",
		TemplateDir:     tplDir,
		SlotTemplate:    filepath.Join(tplDir, "compose.slot.yaml"),
		MigrateTemplate: filepath.Join(tplDir, "compose.migrate.yaml"),
		CaddyTemplate:   filepath.Join(tplDir, "Caddyfile.tmpl"),
		BackupScript:    "/opt/student-app/scripts/backup-db.sh",
		DiskCheckRoot:   "/",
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
		Caddyfile:       filepath.Join(caddyDir, "Caddyfile"),
		CaddyfilePrev:   filepath.Join(caddyDir, "Caddyfile.prev"),
		CaddyfileNext:   filepath.Join(caddyDir, "Caddyfile.next"),
		TemplateDir:     tplDir,
		SlotTemplate:    filepath.Join(tplDir, "compose.slot.yaml"),
		MigrateTemplate: filepath.Join(tplDir, "compose.migrate.yaml"),
		CaddyTemplate:   filepath.Join(tplDir, "Caddyfile.tmpl"),
		BackupScript:    filepath.Join(root, "opt", "student-app", "scripts", "backup-db.sh"),
		DiskCheckRoot:   root,
	}
}
