package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func hongguoVideoTabFixturePayload(episode, url string) string {
	model := map[string]any{"video_duration": 40.0, "video_list": []any{map[string]any{
		"main_url":   url,
		"video_meta": map[string]any{"codec_type": "h264", "definition": "1080p"},
	}}}
	payload, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{
		"video_model_data": map[string]any{episode: map[string]any{"video_model": model}},
	}})
	return string(payload)
}

// TestHongguoVideoTabUsesCatalogRecipe 锁定 N3urda 74532 实测配方：GET + 空字节摘要签名 + 无 body 头。
func TestHongguoVideoTabUsesCatalogRecipe(t *testing.T) {
	const episode = "7698739002622348312"
	payload := hongguoVideoTabFixturePayload(episode, "https://media.example.test/video-tab.mp4")
	d := rankingTestDownloader(t, func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.Path != hongguoVideoTabPath {
			t.Errorf("video_tab 应为 GET %s，实际 %s %s", hongguoVideoTabPath, request.Method, request.URL.Path)
			return rankingHTTPResponse(request, 404, ""), nil
		}
		knownHost := false
		for _, host := range hongguoPlaybackHosts {
			knownHost = knownHost || request.URL.Host == host
		}
		if !knownHost {
			t.Errorf("video_tab 应打已知线路，实际 %s", request.URL.Host)
		}
		query := request.URL.Query()
		if query.Get("video_id") != episode || query.Get("video_id_type") != "0" ||
			query.Get("version_code") != "74532" || query.Get("manifest_version_code") != "74532" || query.Get("channel") != "update_64" {
			t.Errorf("video_tab query 不符 74532 档位配方: %s", request.URL.RawQuery)
		}
		if request.Header.Get("X-Helios") == "" || request.Header.Get("X-Medusa") == "" || request.Header.Get("X-Khronos") == "" {
			t.Error("video_tab V5 签名头缺失")
		}
		if request.Header.Get("X-SS-STUB") != "" {
			t.Error("video_tab 为无 body 请求，不应携带 X-SS-STUB")
		}
		return rankingHTTPResponse(request, http.StatusOK, payload), nil
	})
	media, err := d.resolveHongguoAppMedia(context.Background(), episode)
	if err != nil || media.URL != "https://media.example.test/video-tab.mp4" || media.Quality != 1080 {
		t.Fatalf("video_tab 未解析出分集媒体: media=%+v err=%v", media, err)
	}
	if cached, ok := d.hongguoMediaCache.get(episode); !ok || cached.URL != media.URL {
		t.Fatal("video_tab 结果应写入取流缓存")
	}
}

// TestHongguoPlaybackRotatesDeviceOnEmptyBody 空正文换设备重试（2026-11-19 上游口径）。
func TestHongguoPlaybackRotatesDeviceOnEmptyBody(t *testing.T) {
	const episode = "7708355462780947518"
	payload := hongguoVideoTabFixturePayload(episode, "https://media.example.test/rotated.mp4")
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
	payload := hongguoVideoTabFixturePayload(episode, "https://media.example.test/rotated-route.mp4")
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
