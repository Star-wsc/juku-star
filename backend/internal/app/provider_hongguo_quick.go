package app

import (
	"context"
	"encoding/json"
	"errors"
)

// resolveHongguoAppMediaQuick 快速起播：按线路顺序轻量试一轮；失败即让调用方走完整链路。
func (downloader *Downloader) resolveHongguoAppMediaQuick(ctx context.Context, videoID string) (providerMedia, error) {
	if cached, ok := downloader.hongguoMediaCache.get(videoID); ok {
		return cached, nil
	}
	deviceID, installID := downloader.playbackDeviceIDs()
	payload := map[string]any{
		"biz_param": map[string]any{
			"detail_page_version": 0, "device_level": 4, "disable_digg_stat": false,
			"disable_video_relate_book": false, "need_all_video_definition": true,
			"need_mp4_align": false, "use_os_player": false, "use_server_dns": false,
			"video_platform": 1024,
		},
		"mixed_video_id_map": map[string]any{"1004": []string{videoID}},
		"dr_scene":           "preload",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return providerMedia{}, err
	}
	var lastErr error
	// 2026-11-24 起 video_tab 首选；空正文/异常换线路（N3urda/hongguoTV 0.16.28 口径）。
	for _, host := range hongguoPlaybackHosts {
		if media, tabErr := downloader.hongguoVideoTabMedia(ctx, videoID, deviceID, installID, host); tabErr == nil {
			downloader.hongguoMediaCache.put(videoID, media)
			return media, nil
		} else {
			lastErr = tabErr
		}
		if err := ctx.Err(); err != nil {
			return providerMedia{}, err
		}
		result, err := downloader.hongguoPlaybackV5Request(ctx, body, deviceID, installID, host)
		if err != nil {
			lastErr = err
			continue
		}
		data := nestedMap(result, "data")
		if data == nil {
			lastErr = errors.New(" App 未返回播放信息")
			continue
		}
		bucket := data
		if nested := nestedMap(data, "1004"); len(nested) > 0 {
			bucket = nested
		}
		media, err := parseHongguoAppVideoModel(map[string]any{"data": bucket}, videoID)
		if err != nil {
			lastErr = err
			continue
		}
		downloader.hongguoMediaCache.put(videoID, media)
		return media, nil
	}
	return providerMedia{}, lastErr
}
