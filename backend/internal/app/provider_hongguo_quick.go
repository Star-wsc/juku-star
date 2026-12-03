package app

import (
	"context"
)

// resolveHongguoAppMediaQuick 快速起播：按线路顺序轻量试一轮；失败即让调用方走完整链路。
func (downloader *Downloader) resolveHongguoAppMediaQuick(ctx context.Context, videoID string) (providerMedia, error) {
	if cached, ok := downloader.hongguoMediaCache.get(videoID); ok {
		return cached, nil
	}
	deviceID, installID := downloader.playbackDeviceIDs()
	var lastErr error
	// 2026-12-03 上游口径：批量入口首选（全档位），单集/video_tab 兜底；空正文/异常换线路。
	for _, host := range hongguoPlaybackHosts {
		for _, request := range []func(context.Context, string, string, string, string) (map[string]any, error){
			downloader.hongguoPlaybackV5Request,
			downloader.hongguoSingleModelRequest,
		} {
			result, playerErr := request(ctx, videoID, deviceID, installID, host)
			if ctx.Err() != nil {
				return providerMedia{}, ctx.Err()
			}
			lastErr = playerErr
			if playerErr == nil {
				data := nestedMap(result, "data")
				if data == nil {
					lastErr = errHongguoNoCompatibleMedia
				} else {
					bucket := data
					if nested := nestedMap(data, "1004"); len(nested) > 0 {
						bucket = nested
					}
					if media, err := parseHongguoAppVideoModel(map[string]any{"data": bucket}, videoID); err == nil {
						downloader.hongguoMediaCache.put(videoID, media)
						return media, nil
					} else {
						lastErr = err
					}
				}
			}
		}
		if media, tabErr := downloader.hongguoVideoTabMedia(ctx, videoID, deviceID, installID, host); tabErr == nil {
			downloader.hongguoMediaCache.put(videoID, media)
			return media, nil
		} else {
			lastErr = tabErr
		}
	}
	return providerMedia{}, lastErr
}
