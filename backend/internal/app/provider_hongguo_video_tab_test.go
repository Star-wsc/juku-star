package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func hongguoSingleModelFixturePayload(url string) string {
	model := map[string]any{"video_duration": 40.0, "video_list": []any{map[string]any{
		"main_url":   url,
		"video_meta": map[string]any{"codec_type": "h264", "definition": "1080p"},
	}}}
	payload, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"video_model": model}})
	return string(payload)
}

// TestHongguoSingleModelUsesCurrentRecipe 锁定 N3urda issue #179（2026-12-03）配方：
// 74732 档 + field21=369 + 零 flags 信封 + gzip 请求体；批量入口返回全档位，首选。
func TestHongguoSingleModelUsesCurrentRecipe(t *testing.T) {
	const episode = "7698739002622348312"
	payload := hongguoSingleModelFixturePayload("https://media.example.test/single-model.mp4")
	d := rankingTestDownloader(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost || (request.URL.Path != hongguoPreloadPath && request.URL.Path != hongguoSingleModelPath) {
			t.Errorf("模型入口应为 POST 批量/单集路径，实际 %s %s", request.Method, request.URL.Path)
			return rankingHTTPResponse(request, 404, ""), nil
		}
		query := request.URL.Query()
		if query.Get("version_code") != "74732" ||
			query.Get("version_name") != "7.4.7.32" || query.Get("manifest_version_code") != "74732" {
			t.Errorf("query 不符 74732 档位配方: %s", request.URL.RawQuery)
		}
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("请求体应为 gzip: %v", err)
		}
		decoded, _ := io.ReadAll(zr)
		var flat map[string]any
		decoder := json.NewDecoder(bytes.NewReader(decoded))
		decoder.UseNumber()
		if decoder.Decode(&flat) != nil {
			t.Fatalf("payload 解析失败: %s", decoded)
		}
		if request.URL.Path == hongguoSingleModelPath {
			if flat["video_id"] != episode || flat["source"].(json.Number).String() != "4" {
				t.Errorf("单集 payload 不符配方: %v", flat)
			}
		} else if m := flat["mixed_video_id_map"].(map[string]any)["1004"].([]any); len(m) != 1 || m[0] != episode {
			t.Errorf("批量 payload 不符配方: %v", flat)
		}
		if request.Header.Get("X-Helios") == "" || request.Header.Get("X-Medusa") == "" || request.Header.Get("X-Khronos") == "" {
			t.Error("V5 签名头缺失")
		}
		if request.Header.Get("X-SS-STUB") == "" {
			t.Error("gzip 请求应携带 x-ss-stub")
		}
		return rankingHTTPResponse(request, http.StatusOK, payload), nil
	})
	media, err := d.resolveHongguoAppMedia(context.Background(), episode)
	if err != nil || media.URL != "https://media.example.test/single-model.mp4" || media.Quality != 1080 {
		t.Fatalf("单集接口未解析出媒体: media=%+v err=%v", media, err)
	}
	if cached, ok := d.hongguoMediaCache.get(episode); !ok || cached.URL != media.URL {
		t.Fatal("结果应写入取流缓存")
	}
}

// TestHongguoPlaybackRotatesDeviceOnEmptyBody 空正文换设备重试（2026-11-19 上游口径）。
func TestHongguoPlaybackRotatesDeviceOnEmptyBody(t *testing.T) {
	const episode = "7708355462780947518"
	payload := hongguoSingleModelFixturePayload("https://media.example.test/rotated.mp4")
	used := map[string]bool{}
	d := rankingTestDownloader(t, func(request *http.Request) (*http.Response, error) {
		deviceID := request.URL.Query().Get("device_id")
		used[deviceID] = true
		if deviceID == "800000000000000001" {
			// 第一台设备空正文；换设备后成功。
			return rankingHTTPResponse(request, http.StatusOK, ""), nil
		}
		return rankingHTTPResponse(request, http.StatusOK, payload), nil
	})
	media, err := d.resolveHongguoAppMedia(context.Background(), episode)
	if err != nil || media.URL != "https://media.example.test/rotated.mp4" {
		t.Fatalf("空正文换设备后应取流成功: media=%+v err=%v", media, err)
	}
	if !used["800000000000000001"] || !used["800000000000000002"] {
		t.Fatalf("未按预期轮换设备: used=%v", used)
	}
}

// TestHongguoPlaybackSwitchesRouteOnEmptyBody 首线路空正文时切备用线路（N3urda 0.16.28 口径）。
func TestHongguoPlaybackSwitchesRouteOnEmptyBody(t *testing.T) {
	const episode = "7708355462780947519"
	payload := hongguoSingleModelFixturePayload("https://media.example.test/rotated-route.mp4")
	usedHosts := map[string]bool{}
	d := rankingTestDownloader(t, func(request *http.Request) (*http.Response, error) {
		host := request.URL.Host
		usedHosts[host] = true
		if host == hongguoPlaybackHosts[0] {
			// 首线路空正文；备用线路成功。
			return rankingHTTPResponse(request, http.StatusOK, ""), nil
		}
		return rankingHTTPResponse(request, http.StatusOK, payload), nil
	})
	media, err := d.resolveHongguoAppMedia(context.Background(), episode)
	if err != nil || media.URL != "https://media.example.test/rotated-route.mp4" {
		t.Fatalf("换线路后应取流成功: media=%+v err=%v", media, err)
	}
	if !usedHosts[hongguoPlaybackHosts[0]] || !usedHosts[hongguoPlaybackHosts[1]] {
		t.Fatalf("未按预期切换线路: usedHosts=%v", usedHosts)
	}
}
