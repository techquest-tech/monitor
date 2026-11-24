package monitor

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/carlmjohnson/requests"
	"github.com/techquest-tech/gin-shared/pkg/core"
	"go.uber.org/zap"
)

func Log(operationname string) http.RoundTripper {
	return LogTracying(TracingDetails{
		Optionname:     operationname,
		AppName:        core.AppName,
		AppVersion:     core.Version,
		VerbosityLevel: TracingVerbosityLevelThirdParty,
	}, nil)
}

func LogTracying(fullLogging TracingDetails, rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	return requests.RoundTripFunc(func(req *http.Request) (res *http.Response, err error) {
		// tracing 关闭时仍然执行真实请求并保留错误上报，只是不采集 body/resp、
		// 不再推送 TracingDetails。
		enabled := TracingEnabled()

		start := time.Now()
		// fullLogging := TracingDetails{
		// 	Method:    req.Method,
		// 	UserAgent: req.UserAgent(),
		// 	StartedAt: time.Now(),
		// }
		fullLogging.Method = req.Method
		fullLogging.UserAgent = req.UserAgent()
		fullLogging.StartedAt = time.Now()
		// fullLogging 在闭包里被多条出站请求复用：随内容变化的引用/投影字段必须逐请求
		// 重置，否则上一条请求的大响应引用/摘要会串到本条（本条内容未采集或未超阈值时）。
		fullLogging.BodyBlob = nil
		fullLogging.RespBlob = nil
		fullLogging.BodyBytes = 0
		fullLogging.RespBytes = 0
		fullLogging.RespPrefix = nil
		fullLogging.RespDigest = ""
		uri := req.RequestURI
		if uri == "" {
			uri = req.URL.String()
		}
		fullLogging.Uri = uri
		if index := strings.Index(uri, "?"); index >= 0 {
			uri = uri[:index]
		}
		if fullLogging.Optionname == "" {
			fullLogging.Optionname = fmt.Sprintf("[%s]%s", req.Method, uri)
		}
		logger := zap.L().With(zap.String("Optionname", fullLogging.Optionname))

		logger.Info("outbound request")
		if enabled && req.Body != nil {
			// reqcache := make([]byte, 1024)
			reqcache, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewBuffer(reqcache))
			reqbody := reqcache
			ct := req.Header.Get("Content-Type")
			if req.Method == "POST" && ct == "application/x-www-form-urlencoded" {
				decoded, decodeErr := url.QueryUnescape(string(reqcache))
				if decodeErr == nil {
					reqbody = []byte(decoded)
				}
			}
			fullLogging.Body = reqbody
			fullLogging.BodyEnc = DetectPayloadEncoding(reqbody)
			// 2026-11-23 批次 C：出站请求体此前从不外置，大 body 会继续内联进 stream
			// 与 DuckDB。这里按 thresholdBody 兜底外置；落盘成功后记录只保留引用，
			// 写失败保持内联（与入站/现有失败策略一致）。SpillIfLarge 会登记 ctx 上的
			// BlobRefs（未挂载时静默忽略），不改变已有 tracing 字段。
			if ref := SpillIfLarge(req.Context(), "body", reqbody, fullLogging.Optionname); ref != nil {
				fullLogging.BodyBlob = ref
				fullLogging.Body = nil
				fullLogging.BodyEnc = PayloadEncodingEmpty
			}
		}

		res, err = rt.RoundTrip(req)

		dur := time.Since(start)
		fullLogging.Durtion = dur
		if err != nil {
			wrapError := fmt.Errorf("requst to %s, resp err %v", fullLogging.Uri, err)
			// core.Bus.Publish(core.EventError, wrapError)
			fullLogging.Resp = []byte("error:" + err.Error())
			fullLogging.RespEnc = PayloadEncodingUTF8
			// 传输层失败（timeout / dial / broken pipe）同样要带 AppName 与发生时间：
			// 缺 HappendAT 会让落库端写成 NULL happened_at，该行在时间范围查询里不可见，
			// 也不会推进「表最后写入时间」的新鲜度判据（2026-10-27 P1 误报根因）。
			core.ErrorAdaptor.Push(core.ErrorReport{
				AppName:    errorReportAppName(fullLogging.AppName),
				AppVersion: errorReportAppVersion(fullLogging.AppVersion),
				Error:      wrapError,
				Uri:        fullLogging.Uri,
				HappendAT:  time.Now(),
			})
			logger.Error("outbound request error", zap.Error(wrapError))
		} else {
			var respdetails []byte
			var dumpErr error
			if enabled {
				respdetails, dumpErr = DumpRespBody(res)
				if dumpErr == nil && len(respdetails) > 0 {
					// 2026-11-23 批次 C：出站响应此前没有 spill（Shopify/欣物云等约
					// 50 MiB/天继续内联）。按 thresholdResp 外置，并在内容还在内存里时
					// 算好 prefix/digest（spill 成功后 respdetails 只剩引用）。
					// 先按同一套阈值判断，避免给未达阈值的小响应白算摘要。
					var prefix []byte
					var digest string
					if shouldSpill("resp", respdetails) {
						prefix, digest = Summarize(fullLogging.Optionname, respdetails)
					}
					if ref := SpillIfLarge(req.Context(), "resp", respdetails, fullLogging.Optionname); ref != nil {
						fullLogging.RespBlob = ref
						fullLogging.RespPrefix = prefix
						fullLogging.RespDigest = digest
						fullLogging.Resp = nil
						fullLogging.RespEnc = PayloadEncodingEmpty
					} else {
						fullLogging.Resp = respdetails
						fullLogging.RespEnc = DetectPayloadEncoding(respdetails)
					}
				}
			}
			if dumpErr != nil || res.StatusCode >= 400 {
				rr := core.ErrorReport{
					AppName:    errorReportAppName(fullLogging.AppName),
					AppVersion: errorReportAppVersion(fullLogging.AppVersion),
					Error:      dumpErr,
					Uri:        fullLogging.Uri,
					FullStack:  respdetails,
					HappendAT:  time.Now(),
				}
				if rr.Error == nil {
					rr.Error = fmt.Errorf("res unexpected status code %d", res.StatusCode)
				}
				core.ErrorAdaptor.Push(rr)
			}
			fullLogging.Status = res.StatusCode
			logger.Info("outbound request done", zap.Int("status", res.StatusCode), zap.Duration("duration", dur))
		}

		// core.Bus.Publish(core.EventTracing, fullLogging)
		if enabled {
			TracingAdaptor.Push(fullLogging)
		}
		return
	})
}

func LogOutbound(rt http.RoundTripper) http.RoundTripper {
	return LogTracying(TracingDetails{
		AppName:        core.AppName,
		AppVersion:     core.Version,
		VerbosityLevel: TracingVerbosityLevelThirdParty,
	}, rt)
}

// errorReportAppName 决定错误上报里填的 AppName：优先用调用方通过 LogTracying 传入的
// TracingDetails.AppName（from），为空时回落到进程级 core.AppName。
//
// 为什么必须填：monitor.error → DuckDB monitor_error 的 app_name 来自这里，缺了就只能
// 按 uri/error_text 检索（2026-10-27 复盘发现 prd 表里有 11,499 行 app_name 为空）。
func errorReportAppName(from string) string {
	if from != "" {
		return from
	}
	return core.AppName
}

// errorReportAppVersion 同 errorReportAppName，为空时回落到 core.Version。
func errorReportAppVersion(from string) string {
	if from != "" {
		return from
	}
	return core.Version
}

// emptyBody is an instance of empty reader.
// var emptyBody = io.NopCloser(strings.NewReader(""))

func drainBody(b io.ReadCloser) (r1, r2 io.ReadCloser, err error) {
	if b == nil || b == http.NoBody {
		// No copying needed. Preserve the magic sentinel meaning of NoBody.
		return http.NoBody, http.NoBody, nil
	}
	var buf bytes.Buffer
	if _, err = buf.ReadFrom(b); err != nil {
		return nil, b, err
	}
	if err = b.Close(); err != nil {
		return nil, b, err
	}
	return io.NopCloser(&buf), io.NopCloser(bytes.NewReader(buf.Bytes())), nil
}

func DumpRespBody(resp *http.Response) ([]byte, error) {
	var b bytes.Buffer
	var err error
	var save io.ReadCloser
	savecl := resp.ContentLength

	if resp.Body == nil || resp.ContentLength == 0 {
		// resp.Body = emptyBody
		return []byte{}, nil
	} else {
		save, resp.Body, err = drainBody(resp.Body)
		if err != nil {
			return nil, err
		}
	}

	_, err = io.Copy(&b, resp.Body)
	if err != nil {
		return nil, err
	}

	resp.Body = save
	resp.ContentLength = savecl
	// if err != nil {
	// 	return nil, err
	// }
	return b.Bytes(), nil
}
