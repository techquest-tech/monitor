package monitor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// setupProjectionSpill 把 spill 指向本地临时目录并设置小阈值，便于在单测里触发外置。
func setupProjectionSpill(t *testing.T, key string, bodyThreshold, respThreshold int) {
	t.Helper()
	dir := t.TempDir()
	viper.Set("tracing.blob.key", key)
	viper.Set(key+".path", dir) // type 未注册 → storage 回落本地文件系统
	viper.Set("tracing.blob.thresholdBody", bodyThreshold)
	viper.Set("tracing.blob.thresholdResp", respThreshold)
}

// TestOutboundSpillFillsRespProjection 批次 C1：出站大响应此前没有 spill，现在要
// 外置并带上 resp_prefix/resp_digest；出站大 body 同样外置（不做摘要）。
func TestOutboundSpillFillsRespProjection(t *testing.T) {
	resetTracingConfig(t)
	setupProjectionSpill(t, "projoutbound", 8, 16)
	viper.Set("tracing.blob.prefixBytes", 8)
	viper.Set("tracing.blob.digest.included", []string{"test.outbound"})

	rec := &recorderAdaptor{}
	old := TracingAdaptor
	TracingAdaptor = rec
	t.Cleanup(func() { TracingAdaptor = old })

	payload := `{"sku":"A1","qty":5,"note":"0123456789abcdef"}`
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    200,
			ContentLength: int64(len(payload)),
			Body:          io.NopCloser(strings.NewReader(payload)),
			Header:        make(http.Header),
			Request:       req,
		}, nil
	})

	rt := LogTracying(TracingDetails{Optionname: "test.outbound"}, transport)
	req, err := http.NewRequest(http.MethodPost, "http://example.com/api", strings.NewReader("request-body-long"))
	require.NoError(t, err)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	resp.Body.Close()

	require.Len(t, rec.pushes, 1)
	p := rec.pushes[0]
	require.NotNil(t, p.RespBlob, "超 thresholdResp 的出站响应应外置")
	assert.Empty(t, p.Resp, "外置后不再内联 resp")
	assert.Equal(t, PayloadEncodingEmpty, p.RespEnc)
	assert.Equal(t, `{"sku":"`, string(p.RespPrefix), "prefix 应为前 N 字节")
	assert.Contains(t, p.RespDigest, "sku=A1")
	assert.Contains(t, p.RespDigest, "qty=5")

	require.NotNil(t, p.BodyBlob, "超 thresholdBody 的出站请求体应外置")
	assert.Empty(t, p.Body, "外置后不再内联 body")
	assert.Equal(t, PayloadEncodingEmpty, p.BodyEnc)
}

// TestOutboundSmallContentKeepsInline 未超阈值时保持内联，且不得残留投影字段。
func TestOutboundSmallContentKeepsInline(t *testing.T) {
	resetTracingConfig(t)
	viper.Set("tracing.blob.digest.included", []string{"test.outbound"})

	rec := &recorderAdaptor{}
	old := TracingAdaptor
	TracingAdaptor = rec
	t.Cleanup(func() { TracingAdaptor = old })

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    200,
			ContentLength: 2,
			Body:          io.NopCloser(strings.NewReader("ok")),
			Header:        make(http.Header),
			Request:       req,
		}, nil
	})

	rt := LogTracying(TracingDetails{Optionname: "test.outbound"}, transport)
	req, err := http.NewRequest(http.MethodGet, "http://example.com/api", nil)
	require.NoError(t, err)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	resp.Body.Close()

	require.Len(t, rec.pushes, 1)
	p := rec.pushes[0]
	assert.Nil(t, p.RespBlob)
	assert.Equal(t, "ok", string(p.Resp))
	assert.Nil(t, p.RespPrefix)
	assert.Empty(t, p.RespDigest)
}

// TestGinSpillFillsRespProjection 批次 C1：入站 Gin 中间件外置大响应时要同步填
// resp_prefix/resp_digest（此前只置 RespBlob）。
func TestGinSpillFillsRespProjection(t *testing.T) {
	resetTracingConfig(t)
	gin.SetMode(gin.TestMode)
	setupProjectionSpill(t, "projgin", 1024, 16)
	viper.Set("tracing.blob.prefixBytes", 8)
	viper.Set("tracing.blob.digest.included", []string{"/api/big"})

	rec := &recorderAdaptor{}
	old := TracingAdaptor
	TracingAdaptor = rec
	t.Cleanup(func() { TracingAdaptor = old })

	svc := &GinTracingService{Service: &TracingRequestService{Log: zap.NewNop(), Request: true, Resp: true}}
	r := gin.New()
	r.Use(svc.LogfullRequestDetails)

	payload := `{"sku":"A1","qty":5,"note":"0123456789abcdef"}`
	r.POST("/api/big", func(c *gin.Context) {
		c.String(http.StatusOK, payload)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/big", strings.NewReader("{}"))
	r.ServeHTTP(w, req)

	require.Len(t, rec.pushes, 1)
	p := rec.pushes[0]
	require.NotNil(t, p.RespBlob, "超阈值响应应外置")
	assert.Empty(t, p.Resp)
	assert.Equal(t, `{"sku":"`, string(p.RespPrefix))
	assert.Contains(t, p.RespDigest, "sku=A1")
	assert.Nil(t, p.BodyBlob, "小 body 不应外置")
}
