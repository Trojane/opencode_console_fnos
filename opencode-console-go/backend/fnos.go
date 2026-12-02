package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// AppConfig from env: TRIM_APPNAME, TRIM_API_TOKEN

// TrimGatewayConfig locates the fnOS open-gateway unix socket.
const trimSocket = "/var/run/trim_open_gateway_apiscope.socket"
const trimEndpoint = "http://localhost/api/v1/trimapp"

type trimRequest struct {
	ReqID   string      `json:"reqId"`
	Req     string      `json:"req"`
	AppName string      `json:"appName"`
	Data    interface{} `json:"data"`
}

type trimEnvelopeOut struct {
	ReqID string      `json:"reqId"`
	Code  int         `json:"code"`
	Msg   string      `json:"msg"`
	Data  interface{} `json:"data"`
}

// FnosClient is a thin client over the fnOS open-gateway API.
type FnosClient struct {
	AppName string
	Token   string
}

func NewFnosClient(renv *RuntimeEnv) *FnosClient {
	return &FnosClient{AppName: renv.TRIMAppName, Token: renv.TRIMApiToken}
}

// slowFnosCall：平台调用超过这个时长就记一行日志。平台调用慢是目录页各动作
// 「要等 10 秒」的主要来源，日志里要能看到是哪一步、花了多久。
const slowFnosCall = time.Second

func (c *FnosClient) call(req string, data interface{}) (int, string, interface{}, error) {
	return c.callCtx(context.Background(), req, data)
}

// callCtx 同 call，但服从调用方的 ctx 截止时间：平台卡住时不必等满 10 秒。
func (c *FnosClient) callCtx(ctx context.Context, req string, data interface{}) (int, string, interface{}, error) {
	if c.Token == "" {
		return 1, "TRIM_API_TOKEN 不可用", nil, fmt.Errorf("TRIM_API_TOKEN not set")
	}
	body, _ := json.Marshal(trimRequest{
		ReqID:   fmt.Sprintf("h%d", time.Now().UnixNano()),
		Req:     req,
		AppName: c.AppName,
		Data:    data,
	})
	httpc := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", trimSocket)
			},
		},
		Timeout: 10 * time.Second,
	}
	hreq, err := http.NewRequestWithContext(ctx, "POST", trimEndpoint, bytes.NewReader(body))
	if err != nil {
		return 1, "构造 fnOS 请求失败", nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+c.Token)
	started := time.Now()
	resp, err := httpc.Do(hreq)
	if err != nil {
		if d := time.Since(started); d >= slowFnosCall {
			logWarn("[fnos] %s failed after %s: %v", req, d.Round(time.Millisecond), err)
		}
		return 1, "调用 fnOS 网关失败: " + err.Error(), nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env trimEnvelopeOut
	if err := json.Unmarshal(raw, &env); err != nil {
		return 1, "解析 fnOS 响应失败", nil, err
	}
	if d := time.Since(started); d >= slowFnosCall {
		logWarn("[fnos] %s took %s (code=%d)", req, d.Round(time.Millisecond), env.Code)
	}
	return env.Code, env.Msg, env.Data, nil
}

// GetPlatformConfig reads the fnOS system language and version.
func (c *FnosClient) GetPlatformConfig() (map[string]interface{}, error) {
	code, msg, data, err := c.call("trim.system.getPlatformConfig", map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("fnOS code=%d msg=%s", code, msg)
	}
	if m, ok := data.(map[string]interface{}); ok {
		return m, nil
	}
	return map[string]interface{}{}, nil
}

// ConvertPath 将内部路径转换为语义化路径
func (c *FnosClient) ConvertPath(paths []string, language string) ([]map[string]string, error) {
	if len(paths) == 0 {
		return []map[string]string{}, nil
	}
	if language == "" {
		language = "zh-CN"
	}

	code, msg, data, err := c.call("trim.file.convertPath", map[string]interface{}{
		"path":     paths,
		"language": language,
	})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("fnOS code=%d msg=%s", code, msg)
	}

	// 将 data 转为 JSON 字节，以便尝试两种解析
	b, _ := json.Marshal(data)

	// 1. 尝试直接解析为数组（最常见情况）
	var arr []struct {
		Path         string `json:"path"`
		SemanticPath string `json:"semanticPath"`
	}
	if err := json.Unmarshal(b, &arr); err == nil {
		result := make([]map[string]string, len(arr))
		for i, item := range arr {
			result[i] = map[string]string{
				"path":         item.Path,
				"semanticPath": item.SemanticPath,
			}
		}
		return result, nil
	}

	// 2. 若失败，再尝试解析为包含 status/result 的对象
	var res struct {
		Status int `json:"status"`
		Result []struct {
			Path         string `json:"path"`
			SemanticPath string `json:"semanticPath"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, fmt.Errorf("解析转换响应失败: %v (原始数据: %s)", err, string(b))
	}
	if res.Status != 0 {
		return nil, fmt.Errorf("convert status=%d", res.Status)
	}

	result := make([]map[string]string, len(res.Result))
	for i, item := range res.Result {
		result[i] = map[string]string{
			"path":         item.Path,
			"semanticPath": item.SemanticPath,
		}
	}
	return result, nil
}

// GetUserAccessibleFolders 查询当前用户的已授权目录
// 需要传入 uid（从统一网关获取的当前用户ID）
func (c *FnosClient) GetUserAccessibleFolders(uid int) ([]string, string, error) {
	return c.GetUserAccessibleFoldersCtx(context.Background(), uid)
}

// GetUserAccessibleFoldersCtx 同 GetUserAccessibleFolders，但服从 ctx 的截止时间。
func (c *FnosClient) GetUserAccessibleFoldersCtx(ctx context.Context, uid int) ([]string, string, error) {
	code, msg, data, err := c.callCtx(ctx, "trim.file.getUserAccessibleFolders", map[string]interface{}{
		"uid": uid,
	})
	if err != nil {
		return nil, "", err
	}
	if code != 0 {
		return nil, msg, fmt.Errorf("fnOS code=%d msg=%s", code, msg)
	}
	var res struct {
		Paths []string `json:"paths"`
	}
	b, _ := json.Marshal(data)
	_ = json.Unmarshal(b, &res)
	return res.Paths, msg, nil
}

// DelUserAccessibleFolder 删除用户的授权目录
func (c *FnosClient) DelUserAccessibleFolder(uid int, path string) (bool, string, error) {
	return c.DelUserAccessibleFolderCtx(context.Background(), uid, path)
}

// DelUserAccessibleFolderCtx 同 DelUserAccessibleFolder，但服从 ctx 的截止时间。
func (c *FnosClient) DelUserAccessibleFolderCtx(ctx context.Context, uid int, path string) (bool, string, error) {
	code, msg, _, err := c.callCtx(ctx, "trim.file.delUserAccessibleFolder", map[string]interface{}{
		"uid":  uid,
		"path": path,
	})
	if err != nil {
		return false, "", err
	}
	return code == 0, msg, nil
}
