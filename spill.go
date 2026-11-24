package monitor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
	"github.com/spf13/viper"
	"github.com/techquest-tech/gin-shared/pkg/storage"
	"go.uber.org/zap"
)

// 大字段按大小外溢到 storage（2026-10-12）。
//
// 背景：单条 trace 的 body/resp 实测可达 24 MB（RFID-SCM `/scan.InventoryService/Export`
// 导出的 xlsx 整份内联回传），全量经 Redis Stream → DuckDB 会把内存有限的实例打满
// （2026-10-12 monitor.tracing 涨到 745 MiB 打满 1 GiB 实例，上游静默 111 分钟）。
//
// 与「业务自己落盘」的引用机制（BlobRefs / WithBlobRefs）互补：业务落盘时走那条路
// （零额外上传）；业务没落盘的大字段——如盘点/质检这类查询响应——由本文件按大小兜底，
// 内容写到 storage 留档待查，trace 记录只保留引用。
//
// 2026-11-23 批次 B/C：body 与 resp 的阈值拆分（body 只兜底导入/上传类大包，resp 更敏感），
// 并为「外置的大响应」生成可检索投影：resp_prefix（前 N 字节文本）与 resp_digest
// （白名单接口的 JSON 业务键摘要，k=v 行）。投影必须在内容还在内存里时计算。
//
// 配置（viper，均在 tracing.blob 下）：
//
//	tracing.blob.enabled          bool     是否启用（缺省 true）
//	tracing.blob.threshold        int      旧键：同时作为 body/resp 阈值（兼容；新键优先）
//	tracing.blob.thresholdBody    int      body 触发字节数（缺省 262144 = 256 KiB）
//	tracing.blob.thresholdResp    int      resp 触发字节数（缺省 32768 = 32 KiB）
//	tracing.blob.digest.enabled   bool     是否生成 resp_digest（缺省 true）
//	tracing.blob.digest.included  []string 摘要白名单接口（大小写不敏感子串匹配；空=不摘要）
//	tracing.blob.digest.maxBytes  int      摘要总长上限（缺省 4096）
//	tracing.blob.prefixBytes      int      resp_prefix 截取字节数（缺省 8192）
//	tracing.blob.key              string   storage 配置键（缺省 "fileroot"）
//	tracing.blob.prefix           string   该键根目录下的前缀（缺省 "traceblob"）
//
// 失败策略：写存储失败时**保留内容本身**（不截断、不丢数据）并限频记 error 日志 ——
// 宁可让 streamgc 兜内存，也不静默丢待查记录。
const (
	defaultSpillThreshold     = 128 * 1024 // 旧键 tracing.blob.threshold 的缺省值（仅兼容用）
	defaultSpillThresholdBody = 256 * 1024
	defaultSpillThresholdResp = 32 * 1024
	defaultSpillKey           = "fileroot"
	defaultSpillPrefix        = "traceblob"
	defaultDigestMaxBytes     = 4096
	defaultPrefixBytes        = 8192
	spillErrorInterval        = time.Minute

	// digestMaxScanBytes 是摘要扫描的输入上限：大响应只扫前 256 KiB，避免 token 扫描
	// 在生产端 RPC 返回路径上消耗过多 CPU。
	digestMaxScanBytes = 256 * 1024
	// digestStringMaxRunes 是摘要里单个字符串值的最大字符数（超出截断）。
	digestStringMaxRunes = 128
)

type blobSpillConfig struct {
	Enabled bool
	// Threshold 是旧键 tracing.blob.threshold 的值，仅用于兼容与 kind 未知时的兜底；
	// 实际分流用 ThresholdBody / ThresholdResp。
	Threshold      int
	ThresholdBody  int
	ThresholdResp  int
	Key            string
	Prefix         string
	DigestEnabled  bool
	DigestIncluded []string
	DigestMaxBytes int
	PrefixBytes    int
}

// loadBlobSpillConfig 读取 tracing.blob 配置并套用缺省值（每次调用都读，便于改配置后重启生效；
// 用 viper.Get* 而非 viper.Sub，这样测试与运行期 viper.Set 覆盖同样生效）。
func loadBlobSpillConfig() blobSpillConfig {
	cfg := blobSpillConfig{
		Enabled:        true,
		Threshold:      defaultSpillThreshold,
		ThresholdBody:  defaultSpillThresholdBody,
		ThresholdResp:  defaultSpillThresholdResp,
		Key:            defaultSpillKey,
		Prefix:         defaultSpillPrefix,
		DigestEnabled:  true,
		DigestMaxBytes: defaultDigestMaxBytes,
		PrefixBytes:    defaultPrefixBytes,
	}
	if viper.IsSet("tracing.blob.enabled") {
		cfg.Enabled = viper.GetBool("tracing.blob.enabled")
	}
	// 旧键兼容：若显式配置了 tracing.blob.threshold，则 body/resp 两个阈值都回退到该值；
	// 随后新键（thresholdBody / thresholdResp）单独覆盖，即「新键优先」。
	if v := viper.GetInt("tracing.blob.threshold"); v > 0 {
		cfg.Threshold = v
		cfg.ThresholdBody = v
		cfg.ThresholdResp = v
	}
	if v := viper.GetInt("tracing.blob.thresholdBody"); v > 0 {
		cfg.ThresholdBody = v
	}
	if v := viper.GetInt("tracing.blob.thresholdResp"); v > 0 {
		cfg.ThresholdResp = v
	}
	if v := strings.TrimSpace(viper.GetString("tracing.blob.key")); v != "" {
		cfg.Key = v
	}
	if v := strings.TrimSpace(viper.GetString("tracing.blob.prefix")); v != "" {
		cfg.Prefix = strings.TrimPrefix(v, "/")
	}
	if viper.IsSet("tracing.blob.digest.enabled") {
		cfg.DigestEnabled = viper.GetBool("tracing.blob.digest.enabled")
	}
	if v := viper.GetStringSlice("tracing.blob.digest.included"); len(v) > 0 {
		cfg.DigestIncluded = v
	}
	if v := viper.GetInt("tracing.blob.digest.maxBytes"); v > 0 {
		cfg.DigestMaxBytes = v
	}
	if v := viper.GetInt("tracing.blob.prefixBytes"); v > 0 {
		cfg.PrefixBytes = v
	}
	return cfg
}

// thresholdFor 返回某类内容的触发阈值：body/resp 各自独立；未知 kind 回退旧阈值。
func (c blobSpillConfig) thresholdFor(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "body":
		return c.ThresholdBody
	case "resp":
		return c.ThresholdResp
	default:
		return c.Threshold
	}
}

// shouldSpill 报告 data 是否满足外溢条件（与 SpillIfLarge 的前置判断一致）。
//
// 供「投影必须在内容清空前计算」的调用方先判断，避免对未达阈值的小响应白算
// prefix/digest；只做判断、不写存储。新增阈值来源时需与 SpillIfLarge 同步。
func shouldSpill(kind string, data []byte) bool {
	if len(data) == 0 {
		return false
	}
	cfg := loadBlobSpillConfig()
	return cfg.Enabled && len(data) > cfg.thresholdFor(kind)
}

// SpillIfLarge 在 data 超过对应 kind 的阈值时写入 storage 并返回引用；未启用、未超阈值或写失败返回 nil。
//
// kind 取 "body" / "resp"（决定阈值、文件命名与日志）；nameHint 建议传操作名或 trace ID，
// 仅影响可读性（文件名末尾另有内容 sha 前 8 位，保证不覆盖）。
// 成功时同时把引用登记到 ctx 上的收集器（若已挂载），便于同请求内其它分量复用。
func SpillIfLarge(ctx context.Context, kind string, data []byte, nameHint string) *BlobRef {
	if len(data) == 0 {
		return nil
	}
	cfg := loadBlobSpillConfig()
	if !cfg.Enabled || len(data) <= cfg.thresholdFor(kind) {
		return nil
	}
	ref, err := writeBlobToStorage(cfg, kind, data, nameHint)
	if err != nil {
		logSpillError(cfg, kind, nameHint, len(data), err)
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(kind), "body") {
		AddBodyBlob(ctx, *ref)
	} else {
		AddRespBlob(ctx, *ref)
	}
	return ref
}

// writeBlobToStorage 把内容写入 storage.CreateFs(cfg.Key) 下的 blobPath，返回引用。
func writeBlobToStorage(cfg blobSpillConfig, kind string, data []byte, nameHint string) (*BlobRef, error) {
	fs, release, err := storage.CreateFs(cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("storage.CreateFs(%q): %w", cfg.Key, err)
	}
	defer release()

	sum := sha256.Sum256(data)
	relPath := blobPath(cfg.Prefix, kind, nameHint, sum)
	if dir := filepath.Dir(relPath); dir != "" && dir != "." {
		if err := storage.EnsureDir(fs, dir); err != nil {
			return nil, fmt.Errorf("EnsureDir(%q): %w", dir, err)
		}
	}
	if err := afero.WriteFile(fs, relPath, data, 0o644); err != nil {
		return nil, fmt.Errorf("WriteFile(%q): %w", relPath, err)
	}
	return &BlobRef{
		Key:    cfg.Key,
		Path:   relPath,
		Size:   int64(len(data)),
		SHA256: hex.EncodeToString(sum[:]),
	}, nil
}

// blobPath 生成 "<prefix>/<yyyy>/<mm>/<dd>/<hint>-<kind>-<sha8>.json" 形式的相对路径。
// 路径相对 storage 根（CreateFs 的 key），可直接 fs.Open；sha8 保证同名不覆盖。
func blobPath(prefix, kind, nameHint string, sum [32]byte) string {
	hint := strings.TrimSpace(nameHint)
	if hint == "" {
		hint = "trace"
	}
	hint = storage.SanitizeFileName(strings.Trim(hint, "/"))
	if hint == "" {
		hint = "trace"
	}
	if len(hint) > 80 {
		hint = hint[:80]
	}
	now := time.Now()
	name := fmt.Sprintf("%s-%s-%s.json", hint, kind, hex.EncodeToString(sum[:4]))
	return filepath.ToSlash(filepath.Join(prefix, now.Format("2006"), now.Format("01"), now.Format("02"), name))
}

// PrefixOf 返回 payload 的前 n 字节（按 UTF-8 边界裁齐），返回值是副本，调用方可安全持有；
// n <= 0 或空内容返回 nil。裁齐规则：若切点落在多字节字符的续字节上，回退到该字符首字节，
// 保证返回的文本是完整字符（不会出现半个中文/emoji）。
func PrefixOf(payload []byte, n int) []byte {
	if n <= 0 || len(payload) == 0 {
		return nil
	}
	if n > len(payload) {
		n = len(payload)
	}
	for n > 0 && n < len(payload) && !utf8.RuneStart(payload[n]) {
		n--
	}
	if n == 0 {
		return nil
	}
	out := make([]byte, n)
	copy(out, payload[:n])
	return out
}

// Summarize 计算大响应的检索投影，供外置行落库时写入 resp_prefix / resp_digest：
//   - prefix：前 cfg.PrefixBytes 字节文本（按 UTF-8 边界裁齐）；
//   - digest：cfg.DigestEnabled 且 option 命中 cfg.DigestIncluded 时，用 iostream 方式
//     扫描 JSON，收集标量叶子为 "k=v" 行（键去重、字符串截断、总长受 cfg.DigestMaxBytes 限制）。
//
// digest 只用 json.Decoder.Token() 流式扫描，**不** Unmarshal 到 map：大数组/大响应可以
// 在摘要写满后提前停止。非 JSON、解析失败、未开启或 option 未命中白名单时 digest 为空串。
func Summarize(option string, payload []byte) (prefix []byte, digest string) {
	cfg := loadBlobSpillConfig()
	prefix = PrefixOf(payload, cfg.PrefixBytes)
	if !cfg.DigestEnabled || !digestOptionIncluded(cfg.DigestIncluded, option) {
		return prefix, ""
	}
	return prefix, summarizeJSON(payload, cfg.DigestMaxBytes)
}

// digestOptionIncluded 判断接口是否命中摘要白名单：大小写不敏感的 contains；空列表=不摘要。
func digestOptionIncluded(included []string, option string) bool {
	if len(included) == 0 {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(option))
	for _, item := range included {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if strings.Contains(target, item) {
			return true
		}
	}
	return false
}

// errDigestFull 表示摘要已达到 maxBytes 上限，属于正常提前结束（保留已收集内容）。
var errDigestFull = errors.New("digest full")

// summarizeJSON 用 json.Decoder.Token() 递归扫描 JSON，收集标量叶子为 "k=v" 行。
// 输入最多扫描 digestMaxScanBytes；解析失败返回空串（不返回半截结果）。
func summarizeJSON(payload []byte, maxBytes int) string {
	if len(payload) == 0 || maxBytes <= 0 {
		return ""
	}
	if len(payload) > digestMaxScanBytes {
		payload = payload[:digestMaxScanBytes]
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber() // 数字保留原始文本（避免 float64 精度/格式漂移）
	b := &digestBuilder{limit: maxBytes, seen: make(map[string]struct{})}
	err := scanJSONValue(dec, "", b)
	if err != nil && !errors.Is(err, errDigestFull) {
		return ""
	}
	return b.String()
}

// digestBuilder 累积 "k=v" 行，保证总长（含换行）不超过 limit，并按 key 去重。
type digestBuilder struct {
	b     strings.Builder
	limit int
	seen  map[string]struct{}
}

func (b *digestBuilder) add(key, value string) error {
	if key == "" {
		return nil // 顶层/数组标量没有业务键，忽略
	}
	if _, ok := b.seen[key]; ok {
		return nil
	}
	line := key + "=" + value
	need := len(line)
	if b.b.Len() > 0 {
		need++ // 换行
	}
	if b.b.Len()+need > b.limit {
		return errDigestFull
	}
	if b.b.Len() > 0 {
		b.b.WriteByte('\n')
	}
	b.b.WriteString(line)
	b.seen[key] = struct{}{}
	return nil
}

func (b *digestBuilder) String() string { return b.b.String() }

// scanJSONValue 读取一个 JSON 值：对象按键递归、数组沿用外层键、标量叶子写入摘要。
func scanJSONValue(dec *json.Decoder, key string, b *digestBuilder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				k, _ := kt.(string)
				if err := scanJSONValue(dec, k, b); err != nil {
					return err
				}
			}
			_, err := dec.Token() // 结束的 '}'
			return err
		case '[':
			for dec.More() {
				if err := scanJSONValue(dec, key, b); err != nil {
					return err
				}
			}
			_, err := dec.Token() // 结束的 ']'
			return err
		default:
			return nil
		}
	case nil:
		return nil // null 不构成业务键
	case string:
		return b.add(key, truncateRunes(t, digestStringMaxRunes))
	case json.Number:
		return b.add(key, t.String())
	case bool:
		return b.add(key, strconv.FormatBool(t))
	case float64:
		return b.add(key, strconv.FormatFloat(t, 'f', -1, 64))
	default:
		return b.add(key, fmt.Sprint(t))
	}
}

// truncateRunes 按字符（rune）截断字符串，避免把一个多字节字符切成半个。
func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

var spillLogState sync.Map // key -> time.Time（限频用）

// logSpillError 限频记录外溢失败（每分钟每 key 一条），避免存储不可用时刷爆日志。
func logSpillError(cfg blobSpillConfig, kind, nameHint string, size int, err error) {
	now := time.Now()
	if last, ok := spillLogState.Load(cfg.Key); ok {
		if t, ok := last.(time.Time); ok && now.Sub(t) < spillErrorInterval {
			return
		}
	}
	spillLogState.Store(cfg.Key, now)
	zap.L().Error("blob spill failed, keep content inline",
		zap.String("storageKey", cfg.Key),
		zap.String("prefix", cfg.Prefix),
		zap.String("kind", kind),
		zap.String("nameHint", nameHint),
		zap.Int("size", size),
		zap.Error(err),
	)
}
