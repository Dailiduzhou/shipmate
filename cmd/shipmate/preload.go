package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

type preloadItem struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

type preloadList struct {
	digests map[string]string
	hosts   map[string]bool
}

func (l *preloadList) add(raw string, u *url.URL, digest string) error {
	if prior, ok := l.digests[raw]; ok && prior != digest {
		return errors.New("同一下载地址对应多个 SHA-256 摘要")
	}
	l.digests[raw] = digest
	l.hosts[strings.ToLower(u.Hostname())] = true
	return nil
}

func (c *cli) preload(ctx context.Context, args []string) error {
	f := c.flags("preload")
	ecosystem := f.String("ecosystem", "", "依赖类型 pip 或 npm")
	input := f.String("input", "", "requirements.txt 或 package-lock.json 路径")
	out := f.String("out", "", "预下载清单 JSON 路径")
	base := f.String("pypi-base", "https://pypi.org/pypi", "PyPI JSON API 地址")
	python := f.String("python-tag", "cp312", "目标 CPython 标签")
	platform := f.String("platform-tag", "manylinux", "Linux 二进制轮包平台标签子串")
	dev := f.Bool("include-dev", false, "包含 npm 开发依赖")
	if err := parse(f, args); err != nil {
		return err
	}
	if (*ecosystem != "pip" && *ecosystem != "npm") || *input == "" || *out == "" {
		return errors.New("请指定 --ecosystem pip 或 npm、--input 和 --out")
	}
	file, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer file.Close()
	list := preloadList{make(map[string]string), make(map[string]bool)}
	if *ecosystem == "pip" {
		err = c.pipPreload(ctx, file, &list, *base, *python, *platform)
	} else {
		err = c.npmPreload(ctx, file, &list, *dev)
	}
	if err != nil {
		return err
	}
	items := make([]preloadItem, 0, len(list.digests))
	for _, raw := range slices.Sorted(maps.Keys(list.digests)) {
		items = append(items, preloadItem{raw, list.digests[raw]})
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > 1<<20 {
		return errors.New("清单超过 buildexecd 的 1 MiB 上限，请分批生成并多次指定 -predownload-file")
	}
	if err := atomicfile.WriteEnsureDir(*out, data, 0600); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "已解析 %d 个依赖包。\n", len(items))
	if len(items) > 0 {
		fmt.Fprintln(c.out, "buildexecd -egress-allow-host "+c.redact.RedactString(strings.Join(slices.Sorted(maps.Keys(list.hosts)), " -egress-allow-host ")))
	}
	return nil
}

var preloadHost = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// Only public, stable URLs belong in a reusable preload file.
func (c *cli) preloadURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") ||
		c.redact.RedactString(raw) != raw {
		return nil, errors.New("依赖地址无效，请使用不含凭据、签名或查询参数的公开 URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "::1" && !preloadHost.MatchString(host) {
		return nil, errors.New("依赖主机名无法用于 buildexecd -egress-allow-host")
	}
	loopback := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if u.Scheme != "https" && !(loopback && u.Scheme == "http") {
		return nil, errors.New("依赖地址必须使用 HTTPS")
	}
	return u, nil
}

func preloadGET(ctx context.Context, raw string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errors.New("依赖请求地址无效")
	}
	client := http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("依赖请求失败，请检查网络和镜像地址")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("依赖请求失败，HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

var (
	pipPin      = regexp.MustCompile(`^([a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?)\s*==\s*([vV]?[0-9][a-zA-Z0-9.!+_-]*)$`)
	lowerSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (c *cli) pipPreload(ctx context.Context, input io.Reader, list *preloadList, base, python, platform string) error {
	if _, err := c.preloadURL(base); err != nil {
		return fmt.Errorf("--pypi-base 无效：%w", err)
	}
	if python == "" || platform == "" {
		return errors.New("--python-tag 和 --platform-tag 不能为空")
	}
	scanner := bufio.NewScanner(input)
	pins := make(map[string]int)
	for n := 1; scanner.Scan(); n++ {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pin := pipPin.FindStringSubmatch(line)
		if pin == nil {
			return fmt.Errorf("第 %d 行需固定精确版本，例如 flask==3.1.0", n)
		}
		endpoint := strings.TrimRight(base, "/") + "/" + pin[1] + "/" + pin[2] + "/json"
		if _, seen := pins[endpoint]; !seen {
			pins[endpoint] = n
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	for _, endpoint := range slices.Sorted(maps.Keys(pins)) {
		file, err := resolvePyPI(ctx, endpoint, python, platform)
		if err != nil {
			return fmt.Errorf("第 %d 行：%w", pins[endpoint], err)
		}
		u, err := c.preloadURL(file.URL)
		if err != nil {
			return fmt.Errorf("第 %d 行：%w", pins[endpoint], err)
		}
		if err := list.add(file.URL, u, file.Digests.SHA256); err != nil {
			return err
		}
	}
	return nil
}

type pypiFile struct {
	PackageType, Filename, URL string
	Digests                    struct{ SHA256 string }
}

func resolvePyPI(ctx context.Context, endpoint, python, platform string) (pypiFile, error) {
	var best pypiFile
	body, err := preloadGET(ctx, endpoint)
	if err != nil {
		return best, err
	}
	defer body.Close()
	var release struct{ URLs []pypiFile }
	raw, err := schema.ReadBounded(body, 8<<20)
	if err != nil || json.Unmarshal(raw, &release) != nil {
		return best, errors.New("PyPI JSON 响应无效或超过 8 MiB")
	}
	rank := 0
	for _, file := range release.URLs {
		score := file.rank(python, platform)
		if score > rank || score == rank && file.URL < best.URL {
			best, rank = file, score
		}
	}
	if rank == 0 {
		return best, errors.New("没有兼容的 Python 轮包或 .tar.gz 源码包")
	}
	if !lowerSHA256.MatchString(best.Digests.SHA256) {
		return best, errors.New("PyPI 文件缺少有效的 64 位小写 SHA-256")
	}
	return best, nil
}

func (file pypiFile) rank(python, platform string) int {
	if file.PackageType == "sdist" && strings.HasSuffix(file.Filename, ".tar.gz") {
		return 1
	}
	if file.PackageType != "bdist_wheel" || !strings.HasSuffix(file.Filename, ".whl") {
		return 0
	}
	parts := strings.Split(strings.TrimSuffix(file.Filename, ".whl"), "-")
	if len(parts) < 3 {
		return 0
	}
	tags := parts[len(parts)-3:]
	if (tags[0] == "py3" || tags[0] == "py2.py3") && tags[1] == "none" && tags[2] == "any" {
		return 4
	}
	for _, target := range strings.Split(tags[2], ".") {
		if !strings.Contains(target, "linux") || !(strings.HasSuffix(target, "_x86_64") || strings.HasSuffix(target, "_amd64")) {
			continue
		}
		if !strings.Contains(target, platform) && !(platform == "manylinux" && target == "linux_x86_64") {
			continue
		}
		if tags[0] == python && (tags[1] == python || tags[1] == "abi3" || tags[1] == "none") {
			return 3
		}
		// abi3 wheels also support newer CPython versions.
		if tags[1] == "abi3" && strings.HasPrefix(tags[0], "cp3") && strings.HasPrefix(python, "cp3") {
			minimum, e1 := strconv.Atoi(strings.TrimPrefix(tags[0], "cp"))
			current, e2 := strconv.Atoi(strings.TrimPrefix(python, "cp"))
			if e1 == nil && e2 == nil && minimum <= current {
				return 2
			}
		}
	}
	return 0
}

type npmPackage struct {
	Resolved, Integrity string
	Dev                 bool
}

func (c *cli) npmPreload(ctx context.Context, input io.Reader, list *preloadList, includeDev bool) error {
	var lock struct {
		LockfileVersion int
		Packages        map[string]npmPackage
	}
	raw, err := schema.ReadBounded(input, 16<<20)
	if err != nil || json.Unmarshal(raw, &lock) != nil || lock.Packages == nil || (lock.LockfileVersion != 2 && lock.LockfileVersion != 3) {
		return errors.New("需要带 packages 的 v2/v3 package-lock.json，最大 16 MiB")
	}
	type pin struct{ url, integrity string }
	seen := make(map[pin]bool)
	for _, name := range slices.Sorted(maps.Keys(lock.Packages)) {
		pkg := lock.Packages[name]
		if name == "" || pkg.Resolved == "" || pkg.Dev && !includeDev {
			continue
		}
		key := pin{pkg.Resolved, pkg.Integrity}
		if seen[key] {
			continue
		}
		seen[key] = true
		u, err := c.preloadURL(pkg.Resolved)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(u.Path, ".tgz") {
			return errors.New("npm resolved 需指向 .tgz 文件")
		}
		digest, err := pkg.sha256(ctx)
		if err != nil {
			return err
		}
		if err := list.add(pkg.Resolved, u, digest); err != nil {
			return err
		}
	}
	return nil
}

func (pkg npmPackage) sha256(ctx context.Context) (string, error) {
	kind, encoded, _ := strings.Cut(pkg.Integrity, "-")
	want, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || strings.ContainsAny(encoded, "\r\n") ||
		!(kind == "sha256" && len(want) == sha256.Size || kind == "sha512" && len(want) == sha512.Size) {
		return "", errors.New("npm integrity 需为 sha256- 或 sha512- 加有效的 Base64 摘要")
	}
	if kind == "sha256" {
		return hex.EncodeToString(want), nil
	}
	body, err := preloadGET(ctx, pkg.Resolved)
	if err != nil {
		return "", err
	}
	defer body.Close()
	h256, h512 := sha256.New(), sha512.New()
	const limit = 64 << 20
	n, err := io.Copy(io.MultiWriter(h256, h512), io.LimitReader(body, limit+1))
	if err != nil || n > limit {
		return "", errors.New("npm 包下载失败或超过 64 MiB")
	}
	if !bytes.Equal(h512.Sum(nil), want) {
		return "", errors.New("npm 包 SHA-512 与 integrity 不匹配，请核对锁文件和镜像源")
	}
	return hex.EncodeToString(h256.Sum(nil)), nil
}
