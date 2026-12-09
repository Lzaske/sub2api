//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergePreservingSensitiveCreds_PreservesSensitiveWhenIncomingMissing(t *testing.T) {
	existing := map[string]any{
		"refresh_token": "rt-old",
		"access_token":  "at-old",
		"api_key":       "sk-old",
		"base_url":      "https://old.example.com",
	}
	incoming := map[string]any{
		"base_url":      "https://new.example.com",
		"model_mapping": map[string]any{"foo": "bar"},
	}

	out := MergePreservingSensitiveCreds(existing, incoming)

	require.Equal(t, "rt-old", out["refresh_token"], "incoming 没传 refresh_token，应保留 existing")
	require.Equal(t, "at-old", out["access_token"])
	require.Equal(t, "sk-old", out["api_key"])
	require.Equal(t, "https://new.example.com", out["base_url"], "非敏感键由 incoming 决定")
	require.Equal(t, map[string]any{"foo": "bar"}, out["model_mapping"])
}

func TestMergePreservingSensitiveCreds_OverwritesWhenIncomingProvidesSensitive(t *testing.T) {
	existing := map[string]any{
		"refresh_token": "rt-old",
		"api_key":       "sk-old",
	}
	incoming := map[string]any{
		"refresh_token": "rt-new",
		// 显式没传 api_key —— 应保留
	}
	out := MergePreservingSensitiveCreds(existing, incoming)
	require.Equal(t, "rt-new", out["refresh_token"], "incoming 显式传入应覆盖")
	require.Equal(t, "sk-old", out["api_key"], "incoming 没传应保留")
}

func TestMergePreservingSensitiveCreds_DoesNotMutateInputs(t *testing.T) {
	existing := map[string]any{"refresh_token": "rt"}
	incoming := map[string]any{"base_url": "x"}

	_ = MergePreservingSensitiveCreds(existing, incoming)

	require.Equal(t, "rt", existing["refresh_token"])
	require.NotContains(t, existing, "base_url")
	require.Equal(t, "x", incoming["base_url"])
	require.NotContains(t, incoming, "refresh_token")
}

func TestMergePreservingSensitiveCreds_NilInputs(t *testing.T) {
	out := MergePreservingSensitiveCreds(nil, map[string]any{"base_url": "x"})
	require.Equal(t, "x", out["base_url"])
	require.NotContains(t, out, "refresh_token")

	out2 := MergePreservingSensitiveCreds(map[string]any{"refresh_token": "rt"}, nil)
	require.Equal(t, "rt", out2["refresh_token"])
}

func TestMergePreservingSensitiveCreds_NonSensitiveDeletionAllowed(t *testing.T) {
	existing := map[string]any{
		"refresh_token": "rt",
		"base_url":      "https://old",
		"project_id":    "p1",
	}
	incoming := map[string]any{
		"base_url": "https://new",
		// 不带 project_id —— 等同删除（非敏感键由 incoming 决定）
	}
	out := MergePreservingSensitiveCreds(existing, incoming)
	require.Equal(t, "rt", out["refresh_token"], "敏感键保留")
	require.Equal(t, "https://new", out["base_url"])
	require.NotContains(t, out, "project_id", "非敏感键 incoming 不传 = 删除")
}

func TestIsSensitiveCredentialKey(t *testing.T) {
	require.True(t, IsSensitiveCredentialKey("refresh_token"))
	require.True(t, IsSensitiveCredentialKey("api_key"))
	require.True(t, IsSensitiveCredentialKey("private_key"))
	require.True(t, IsSensitiveCredentialKey("newapi_mgmt_token"),
		"new-api 管理令牌能读余额/分组倍率/令牌列表，必须按敏感键脱敏")
	require.False(t, IsSensitiveCredentialKey("newapi_uid"), "UID 不是秘密，可随响应返回")
	require.False(t, IsSensitiveCredentialKey("base_url"))
	require.False(t, IsSensitiveCredentialKey(""))
	require.False(t, IsSensitiveCredentialKey("model_mapping"))
}

// TestMergePreservingSensitiveCreds_KeepsNewAPIMgmtToken 守住前端「留空不清」
// 的实际保证：脱敏后的全对象 PUT 不带 newapi_mgmt_token，合并时必须保留旧值，
// 否则编辑账号的其它字段就会把已填的管理令牌抹掉。
func TestMergePreservingSensitiveCreds_KeepsNewAPIMgmtToken(t *testing.T) {
	existing := map[string]any{
		"api_key":           "sk-inference",
		"newapi_mgmt_token": "mgmt-secret",
		"newapi_uid":        "6947",
		"base_url":          "https://old",
	}
	// 前端编辑其它字段：脱敏响应里没有敏感键，spread 之后也不会带上。
	incoming := map[string]any{
		"base_url":   "https://new",
		"newapi_uid": "6947",
	}
	out := MergePreservingSensitiveCreds(existing, incoming)
	require.Equal(t, "mgmt-secret", out["newapi_mgmt_token"], "管理令牌必须保留")
	require.Equal(t, "sk-inference", out["api_key"])
	require.Equal(t, "https://new", out["base_url"])

	// 显式旋转：incoming 提供了就要覆盖。
	rotated := MergePreservingSensitiveCreds(existing, map[string]any{
		"newapi_mgmt_token": "mgmt-new",
	})
	require.Equal(t, "mgmt-new", rotated["newapi_mgmt_token"])
}
