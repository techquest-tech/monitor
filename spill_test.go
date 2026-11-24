package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/viper"
)

// TestBlobPath 覆盖路径生成约定：前缀 + 年/月/日目录 + "<hint>-<kind>-<sha8>.json"。
func TestBlobPath(t *testing.T) {
	sum := sha256.Sum256([]byte("hello"))
	got := blobPath("traceblob", "resp", "/v1/xxy/qcquery/today", sum)

	if !strings.HasPrefix(got, "traceblob/") {
		t.Fatalf("缺少 prefix: %s", got)
	}
	if strings.Contains(got, "//") {
		t.Fatalf("出现空目录段: %s", got)
	}
	if want := "-resp-" + hex.EncodeToString(sum[:4]) + ".json"; !strings.HasSuffix(got, want) {
		t.Fatalf("文件名后缀不符 %q: %s", want, got)
	}
	if base := filepath.Base(got); base == "" || base == "." || strings.Contains(base, "/") {
		t.Fatalf("非法文件名: %q", base)
	}
}

// TestBlobPathHintSanitized hint 为空/纯分隔符/超长时都必须生成合法文件名（不越界、不带路径分隔符）。
func TestBlobPathHintSanitized(t *testing.T) {
	sum := sha256.Sum256([]byte("x"))
	for _, hint := range []string{"", "   ", "////", strings.Repeat("a", 300)} {
		got := blobPath("traceblob", "body", hint, sum)
		base := filepath.Base(got)
		if base == "" || base == "." || base == "/" || strings.Contains(base, "/") {
			t.Fatalf("hint=%q 生成非法文件名: %q", hint, got)
		}
		if len(base) > 200 {
			t.Fatalf("hint=%q 文件名过长(%d): %s", hint, len(base), base)
		}
	}
}

// TestLoadBlobSpillConfigDefaults 缺省值必须就是需求：启用 + 128 KiB + fileroot + traceblob。
func TestLoadBlobSpillConfigDefaults(t *testing.T) {
	viper.Reset()
	cfg := loadBlobSpillConfig()
	if !cfg.Enabled {
		t.Fatalf("缺省应启用: %+v", cfg)
	}
	if cfg.Threshold != 128*1024 {
		t.Fatalf("缺省阈值应为 128 KiB，实际 %d", cfg.Threshold)
	}
	if cfg.Key != "fileroot" || cfg.Prefix != "traceblob" {
		t.Fatalf("缺省 storage key/prefix 不符: %+v", cfg)
	}
}

// TestLoadBlobSpillConfigOverride 运行期覆盖（viper.Set）要生效。
func TestLoadBlobSpillConfigOverride(t *testing.T) {
	viper.Reset()
	viper.Set("tracing.blob.enabled", false)
	viper.Set("tracing.blob.threshold", 4096)
	viper.Set("tracing.blob.key", "traceblob")
	viper.Set("tracing.blob.prefix", "/blobs/")
	cfg := loadBlobSpillConfig()
	if cfg.Enabled || cfg.Threshold != 4096 || cfg.Key != "traceblob" || cfg.Prefix != "blobs/" {
		t.Fatalf("覆盖未生效: %+v", cfg)
	}
}

// TestSpillIfLargeWritesToStorage 超阈值必须落盘且引用字段正确（用本地 storage 兜底后端验证）。
func TestSpillIfLargeWritesToStorage(t *testing.T) {
	viper.Reset()
	dir := t.TempDir()
	viper.Set("tracing.blob.key", "testblob")
	viper.Set("testblob.path", dir) // type 未注册 → storage 回落本地文件系统
	viper.Set("tracing.blob.threshold", 8)

	data := []byte("0123456789abcdef")
	ref := SpillIfLarge(context.Background(), "resp", data, "op")
	if ref == nil {
		t.Fatal("超过阈值应返回引用")
	}
	if ref.Key != "testblob" {
		t.Fatalf("Key 不符: %s", ref.Key)
	}
	if ref.Size != int64(len(data)) {
		t.Fatalf("Size 不符: %d", ref.Size)
	}
	sum := sha256.Sum256(data)
	if ref.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("SHA256 不符: %s", ref.SHA256)
	}
	got, err := os.ReadFile(filepath.Join(dir, ref.Path))
	if err != nil {
		t.Fatalf("文件未落盘: %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("落盘内容不一致: %q", string(got))
	}
}

// TestSpillIfLargeSkipsSmall 未超阈值不得落盘、不得返回引用。
func TestSpillIfLargeSkipsSmall(t *testing.T) {
	viper.Reset()
	dir := t.TempDir()
	viper.Set("tracing.blob.key", "testblobs")
	viper.Set("testblobs.path", dir)
	viper.Set("tracing.blob.threshold", 1024)

	if ref := SpillIfLarge(context.Background(), "body", []byte("small"), "op"); ref != nil {
		t.Fatalf("未超阈值不应外溢: %+v", ref)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("未超阈值不应写文件，实际 %d 个", len(entries))
	}
}

// TestLoadBlobSpillConfigThresholdSplitDefaults 批次 B：body/resp 阈值拆分后的缺省值，
// 以及 prefix/digest 相关新配置的缺省。
func TestLoadBlobSpillConfigThresholdSplitDefaults(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	cfg := loadBlobSpillConfig()
	if cfg.ThresholdBody != 256*1024 {
		t.Fatalf("thresholdBody 缺省应为 256 KiB，实际 %d", cfg.ThresholdBody)
	}
	if cfg.ThresholdResp != 32*1024 {
		t.Fatalf("thresholdResp 缺省应为 32 KiB，实际 %d", cfg.ThresholdResp)
	}
	if !cfg.DigestEnabled {
		t.Fatalf("digest 缺省应启用: %+v", cfg)
	}
	if cfg.DigestMaxBytes != 4096 || cfg.PrefixBytes != 8192 {
		t.Fatalf("digest.maxBytes/prefixBytes 缺省不符: %+v", cfg)
	}
	if len(cfg.DigestIncluded) != 0 {
		t.Fatalf("digest.included 缺省应为空（不摘要）: %+v", cfg.DigestIncluded)
	}
}

// TestLoadBlobSpillConfigLegacyThresholdCompat 旧键 tracing.blob.threshold 仍生效：
// 未配置新键时 body/resp 都回退到旧值；新键优先。
func TestLoadBlobSpillConfigLegacyThresholdCompat(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	// 仅旧键：两个阈值都变成旧值（保持 0.4.x 行为）。
	viper.Set("tracing.blob.threshold", 5000)
	cfg := loadBlobSpillConfig()
	if cfg.ThresholdBody != 5000 || cfg.ThresholdResp != 5000 {
		t.Fatalf("旧 threshold 应同时作用于 body/resp: %+v", cfg)
	}

	// 新键单独覆盖，即「新键优先」。
	viper.Set("tracing.blob.thresholdBody", 7000)
	cfg = loadBlobSpillConfig()
	if cfg.ThresholdBody != 7000 || cfg.ThresholdResp != 5000 {
		t.Fatalf("thresholdBody 新键应优先: %+v", cfg)
	}
	viper.Set("tracing.blob.thresholdResp", 9000)
	cfg = loadBlobSpillConfig()
	if cfg.ThresholdBody != 7000 || cfg.ThresholdResp != 9000 {
		t.Fatalf("thresholdResp 新键应优先: %+v", cfg)
	}

	// 只配置新键之一时，另一个仍是新键缺省值（不被旧键缺省 128 KiB 污染）。
	viper.Reset()
	viper.Set("tracing.blob.thresholdBody", 100)
	cfg = loadBlobSpillConfig()
	if cfg.ThresholdBody != 100 || cfg.ThresholdResp != 32*1024 {
		t.Fatalf("未配置的 resp 阈值应保持新缺省: %+v", cfg)
	}
}

// TestSpillIfLargeKindThresholds 同一份内容按 kind 分流：body 用大阈值、resp 用小阈值。
func TestSpillIfLargeKindThresholds(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	dir := t.TempDir()
	viper.Set("tracing.blob.key", "testblobkind")
	viper.Set("testblobkind.path", dir)
	viper.Set("tracing.blob.thresholdBody", 100)
	viper.Set("tracing.blob.thresholdResp", 10)

	data := []byte("0123456789abcdef") // 16 B：> resp 阈值 10，< body 阈值 100
	if ref := SpillIfLarge(context.Background(), "body", data, "op"); ref != nil {
		t.Fatalf("body 未超阈值不应外溢: %+v", ref)
	}
	if ref := SpillIfLarge(context.Background(), "resp", data, "op"); ref == nil {
		t.Fatal("resp 超阈值应外溢")
	}
}

// TestPrefixOf 前缀截取：UTF-8 边界裁齐、返回副本、边界值处理。
func TestPrefixOf(t *testing.T) {
	s := "中文abc" // 3 + 3 + 1 + 1 + 1 = 9 字节
	if got := PrefixOf([]byte(s), 100); string(got) != s {
		t.Fatalf("n 超过内容长度应返回全文: %q", got)
	}
	if got := PrefixOf([]byte(s), 3); string(got) != "中" {
		t.Fatalf("n 落在字符边界应完整返回: %q", got)
	}
	// 4 落在「文」的第二字节 → 回退到「中」。
	if got := PrefixOf([]byte(s), 4); string(got) != "中" {
		t.Fatalf("n 落在多字节字符中间应回退到完整字符: %q", got)
	}
	// emoji 4 字节：n=2 完全落在字符内部 → 空。
	if got := PrefixOf([]byte("😀ab"), 2); got != nil {
		t.Fatalf("切点不足以容纳完整字符时应返回 nil，实际 %q", got)
	}
	if got := PrefixOf([]byte(s), 0); got != nil {
		t.Fatalf("n=0 应返回 nil")
	}
	if got := PrefixOf(nil, 10); got != nil {
		t.Fatalf("空内容应返回 nil")
	}
	// 返回值必须是副本，不能引用调用方缓冲区。
	src := []byte("hello")
	copyPrefix := PrefixOf(src, 3)
	copyPrefix[0] = 'X'
	if string(src) != "hello" {
		t.Fatalf("PrefixOf 必须返回副本，原内容被修改: %q", src)
	}
}

// TestSummarizeJSON 正常 JSON：前缀截取 + 标量叶子摘要（去重、数字原样、嵌套/数组）。
func TestSummarizeJSON(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("tracing.blob.digest.included", []string{"scan.InventoryService/Submit"})
	viper.Set("tracing.blob.prefixBytes", 8)

	payload := []byte(`{"sku":"A1","qty":3,"ok":true,"items":[{"epc":"E1"},{"epc":"E2"}],"nested":{"order_no":"SO1"}}`)
	prefix, digest := Summarize("/scan.InventoryService/Submit", payload)
	if string(prefix) != `{"sku":"` {
		t.Fatalf("prefix 应为前 8 字节，实际 %q", prefix)
	}
	for _, want := range []string{"sku=A1", "qty=3", "ok=true", "epc=E1", "order_no=SO1"} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest 缺少 %q: %q", want, digest)
		}
	}
	// 同一业务键只保留首次出现（epc 去重）。
	if strings.Count(digest, "epc=") != 1 {
		t.Errorf("digest 应按键去重: %q", digest)
	}
	if strings.Contains(digest, "E2") {
		t.Errorf("重复键的后续值不应进入 digest: %q", digest)
	}
}

// TestSummarizeWhitelistMiss 未命中白名单 / digest 关闭时只回前缀，不生成摘要。
func TestSummarizeWhitelistMiss(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("tracing.blob.digest.included", []string{"scan.InventoryService/Submit"})
	payload := []byte(`{"sku":"A1"}`)

	if prefix, digest := Summarize("/other/path", payload); len(prefix) == 0 || digest != "" {
		t.Fatalf("白名单未命中应无 digest: prefix=%q digest=%q", prefix, digest)
	}
	viper.Set("tracing.blob.digest.enabled", false)
	if _, digest := Summarize("/scan.InventoryService/Submit", payload); digest != "" {
		t.Fatalf("digest 关闭后不应生成摘要: %q", digest)
	}
	// 空白名单 = 不摘要。
	viper.Reset()
	if _, digest := Summarize("/scan.InventoryService/Submit", payload); digest != "" {
		t.Fatalf("白名单为空时不应生成摘要: %q", digest)
	}
}

// TestSummarizeInvalidJSON 非法 JSON：前缀照常（纯字节截取），摘要必须为空。
func TestSummarizeInvalidJSON(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("tracing.blob.digest.included", []string{"op"})
	viper.Set("tracing.blob.prefixBytes", 8)

	prefix, digest := Summarize("op", []byte("not-json{"))
	if string(prefix) != "not-json" {
		t.Fatalf("非法 JSON 的 prefix 仍应可用: %q", prefix)
	}
	if digest != "" {
		t.Fatalf("非法 JSON 应返回空 digest，实际 %q", digest)
	}
}

// TestSummarizeLargeArrayTruncated 大数组：摘要写满 maxBytes 即停，不扫描完整个响应。
func TestSummarizeLargeArrayTruncated(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("tracing.blob.digest.included", []string{"op"})
	viper.Set("tracing.blob.digest.maxBytes", 64)

	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := 0; i < 2000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		// 每项用不同键，保证摘要会「写满即停」，而不是被键去重后扫完整个响应。
		fmt.Fprintf(&b, `{"k%04d":%d}`, i, i)
	}
	b.WriteString(`]}`)

	_, digest := Summarize("op", []byte(b.String()))
	if digest == "" {
		t.Fatal("大数组也应生成摘要（截断前若干项）")
	}
	if len(digest) > 64 {
		t.Fatalf("digest 超过 maxBytes: len=%d %q", len(digest), digest)
	}
	// 达到上限后必须提前停止，不能把 2000 项全扫完。
	if strings.Contains(digest, "k1999=") {
		t.Fatalf("digest 写满后应提前停止: %q", digest)
	}
}

// TestSummarizeStringTruncated 摘要里的字符串值按 128 字符截断（按 rune，不切坏多字节字符）。
func TestSummarizeStringTruncated(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("tracing.blob.digest.included", []string{"op"})
	long := strings.Repeat("中", 200)
	payload := []byte(`{"desc":"` + long + `"}`)

	_, digest := Summarize("op", payload)
	if digest == "" {
		t.Fatal("应生成摘要")
	}
	value := strings.TrimPrefix(digest, "desc=")
	if !utf8.ValidString(value) {
		t.Fatalf("截断后应仍是合法 UTF-8: %q", value)
	}
	if got := utf8.RuneCountInString(value); got != 128 {
		t.Fatalf("字符串值应截断到 128 字符，实际 %d", got)
	}
}

// TestSpillIfLargeDisabled 关闭开关后即使超阈值也不落盘。
func TestSpillIfLargeDisabled(t *testing.T) {
	viper.Reset()
	dir := t.TempDir()
	viper.Set("tracing.blob.enabled", false)
	viper.Set("tracing.blob.key", "testblobd")
	viper.Set("testblobd.path", dir)
	viper.Set("tracing.blob.threshold", 1)

	if ref := SpillIfLarge(context.Background(), "resp", []byte("x"), "op"); ref != nil {
		t.Fatalf("开关关闭不应外溢: %+v", ref)
	}
}
