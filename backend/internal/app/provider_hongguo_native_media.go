package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 播放接口只接受被服务端信任的设备身份；复用同机官方红果 App 身份。
const (
	hongguoPlaybackOfficialDeviceID  = "3471634475833546"
	hongguoPlaybackOfficialInstallID = "1342981674659067"
)

// hongguoEmptyCooldown 连续空包后的全局冷却，避免把上游限流打满。
var (
	hongguoEmptyMu       sync.Mutex
	hongguoEmptyCount    int
	hongguoEmptyPauseEnd time.Time
)

// errHongguoEmptyPlaybackBody 上游取流接口"HTTP 200 + 空正文"，多为设备身份被判无效，换设备可重试。
var errHongguoEmptyPlaybackBody = errors.New(" App 接口返回空正文（HTTP 200）")

// errHongguoNoCompatibleMedia 上游只返回不兼容编码的媒体，换设备可重试。
var errHongguoNoCompatibleMedia = errors.New(" App 未返回兼容的媒体")

func hongguoEmptyHit() {
	hongguoEmptyMu.Lock()
	defer hongguoEmptyMu.Unlock()
	hongguoEmptyCount++
	if hongguoEmptyCount >= 3 {
		hongguoEmptyPauseEnd = time.Now().Add(1 * time.Minute)
		hongguoEmptyCount = 0
	}
}

func hongguoEmptyOK() {
	hongguoEmptyMu.Lock()
	hongguoEmptyCount = 0
	hongguoEmptyMu.Unlock()
}

func hongguoEmptyWait(ctx context.Context) error {
	hongguoEmptyMu.Lock()
	until := hongguoEmptyPauseEnd
	hongguoEmptyMu.Unlock()
	if time.Now().After(until) {
		return nil
	}
	select {
	case <-time.After(time.Until(until)):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hongguoPlaybackHosts 取流线路（N3urda/hongguoTV 0.16.28 备用线路口径）：上游空正文/异常时按序切换。
var hongguoPlaybackHosts = []string{
	"reading.snssdk.com",
	"api5-normal-sinfonlineb.fqnovel.com",
	"api5-normal-hl.fqnovel.com",
	"api5-normal-lf.fqnovel.com",
}

// hongguoVideoTabUserAgent video_tab GET 的官方客户端形态（N3urda/hongguoTV 实测）。
const hongguoVideoTabUserAgent = "com.phoenix.read/73932 (Linux; U; Android 16; zh_CN; 25053RT47C; Build/BP2A.250605.031.A3; Cronet/TTNetVersion:04657795 2026-01-23 QuicVersion:c67e9834 2025-09-08)"

// hongguoVideoTabMedia 2026-11-24 上游口径：取流首选 video_tab 入口（B 域 + 7.3.5.32 目录 query + 无 body V5 签名）。
func (downloader *Downloader) hongguoVideoTabMedia(ctx context.Context, videoID, deviceID, installID, host string) (providerMedia, error) {
	result, err := downloader.hongguoVideoTabRequest(ctx, videoID, deviceID, installID, host)
	if err != nil {
		return providerMedia{}, err
	}
	entry := nestedMap(nestedMap(nestedMap(result, "data"), "video_model_data"), videoID)
	if len(entry) == 0 {
		return providerMedia{}, errors.New(" App video_tab 未返回所请求分集的播放信息")
	}
	return parseHongguoAppVideoModel(map[string]any{"data": entry}, videoID)
}

// hongguoVideoTabRequest 与模型请求共享 74532 设备/版本档；GET 以空字节摘要参与签名，请求不带 body/POST 头。
func (downloader *Downloader) hongguoVideoTabRequest(ctx context.Context, videoID, deviceID, installID, host string) (map[string]any, error) {
	query := hongguoPlaybackQuery(deviceID, installID)
	query.Set("video_id", videoID)
	query.Set("video_id_type", "0")
	query.Set("device_level", "1")
	query.Set("need_all_video_definition", "1")
	query.Set("need_mp4_align", "0")
	query.Set("use_os_player", "0")
	query.Set("video_platform", "1024")
	query.Set("source", "0")
	query.Set("from_video_id", "")
	address := "https://" + host + hongguoVideoTabPath
	signedURL, headers, err := hongguoV5Sign(address, query, []byte{}, time.Now())
	if err != nil {
		return nil, err
	}
	// 空字节只作签名输入：GET 不携带 x-ss-stub / Content-Type。
	delete(headers, "X-SS-STUB")
	delete(headers, "Content-Type")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	request.Header.Set("User-Agent", hongguoVideoTabUserAgent)
	request.Header.Set("Accept", "application/json; charset=utf-8")
	request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	response, err := downloader.doPreparedCatalogRequest(request, 20*time.Second, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, providerMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(" App video_tab HTTP %d", response.StatusCode)
	}
	if len(content) == 0 {
		return nil, fmt.Errorf(" App video_tab：%w", errHongguoEmptyPlaybackBody)
	}
	if len(content) > providerMaxBodyBytes {
		return nil, errors.New(" App video_tab 响应超出大小限制")
	}
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil || result == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New(" App video_tab 响应格式异常")
	}
	code := firstNonEmpty(mapString(result, "code", "Code", "status_code"), mapString(nestedMap(result, "BaseResp"), "StatusCode"))
	if code != "" && code != "0" {
		return nil, fmt.Errorf(" App video_tab 业务错误：%s", truncate(code, 20))
	}
	return result, nil
}

func (downloader *Downloader) resolveHongguoAppMedia(ctx context.Context, videoID string) (providerMedia, error) {
	if !hongguoNumericID.MatchString(videoID) {
		return providerMedia{}, errors.New("视频 ID 无效")
	}
	if cached, ok := downloader.hongguoMediaCache.get(videoID); ok {
		return cached, nil
	}
	if err := hongguoEmptyWait(ctx); err != nil {
		return providerMedia{}, err
	}
	// 2026-12-03 上游口径：video_model/v1 平铺单集首选，video_tab 兜底；空正文/异常时换线路，再换辅助设备。
	if err := downloader.ensureHongguoDevice(ctx, nil); err != nil {
		return providerMedia{}, fmt.Errorf("红果设备准备失败：%w", err)
	}
	deviceID, installID, _ := downloader.hongguoDevice()
	rejected := make(map[string]bool)
	for rotations := 0; ; rotations++ {
		var mediaErr error
		for _, host := range hongguoPlaybackHosts {
			for _, request := range []func(context.Context, string, string, string, string) (map[string]any, error){
				downloader.hongguoPlaybackV5Request,
				downloader.hongguoSingleModelRequest,
			} {
				result, playerErr := request(ctx, videoID, deviceID, installID, host)
				if ctx.Err() != nil {
					return providerMedia{}, ctx.Err()
				}
				mediaErr = playerErr
				if playerErr == nil {
					data := nestedMap(result, "data")
					if data == nil {
						mediaErr = errors.New(" App 未返回所请求分集的播放信息")
					} else {
						bucket := data
						if nested := nestedMap(data, "1004"); len(nested) > 0 {
							bucket = nested
						}
						parsedMedia, parseErr := parseHongguoAppVideoModel(map[string]any{"data": bucket}, videoID)
						if parseErr == nil {
							hongguoEmptyOK()
							downloader.hongguoMediaCache.put(videoID, parsedMedia)
							return parsedMedia, nil
						}
						mediaErr = parseErr
					}
				}
			}
			tabMedia, tabErr := downloader.hongguoVideoTabMedia(ctx, videoID, deviceID, installID, host)
			if tabErr == nil {
				hongguoEmptyOK()
				downloader.hongguoMediaCache.put(videoID, tabMedia)
				return tabMedia, nil
			}
			if ctx.Err() != nil {
				return providerMedia{}, ctx.Err()
			}
			mediaErr = tabErr
		}
		// 全部线路空正文/不兼容编码才值得换设备重试。
		if !errors.Is(mediaErr, errHongguoNoCompatibleMedia) && !errors.Is(mediaErr, errHongguoEmptyPlaybackBody) {
			return providerMedia{}, mediaErr
		}
		if rotations >= hongguoDeviceRotations {
			hongguoEmptyHit()
			downloader.hongguoMediaCache.fail(videoID)
			return providerMedia{}, mediaErr
		}
		rejected[deviceID] = true
		if switchErr := downloader.ensureHongguoDevice(ctx, rejected); switchErr != nil {
			return providerMedia{}, fmt.Errorf("%w（辅助设备切换失败：%v）", mediaErr, switchErr)
		}
		deviceID, installID, _ = downloader.hongguoDevice()
		downloader.recordDiagnostic(diagnosticEvent{Level: "warn", Event: "provider.hongguo.device_rotation", Source: sourceHongguo,
			Message: "取流空正文，已切换辅助设备重试：" + publicError(mediaErr).Error()})
	}
}

// hongguoPlaybackV5Request 批量入口（首选）：签名修正后返回全档位（360p~1080p）。
func (downloader *Downloader) hongguoPlaybackV5Request(ctx context.Context, videoID, deviceID, installID, host string) (map[string]any, error) {
	raw, err := json.Marshal(map[string]any{
		"biz_param": map[string]any{
			"detail_page_version": 0, "device_level": 4, "disable_digg_stat": false,
			"disable_video_relate_book": false, "need_all_video_definition": true,
			"need_mp4_align": false, "use_os_player": false, "use_server_dns": false,
			"video_platform": 1024,
		},
		"mixed_video_id_map": map[string]any{"1004": []string{videoID}},
		"dr_scene":           "preload",
	})
	if err != nil {
		return nil, err
	}
	return downloader.hongguoPostModel(ctx, "https://"+host+hongguoPreloadPath, raw, deviceID, installID)
}

// hongguoSingleModelRequest 单集平铺入口（兜底）：批量入口空正文时使用（N3urda issue #179 口径）。
func (downloader *Downloader) hongguoSingleModelRequest(ctx context.Context, videoID, deviceID, installID, host string) (map[string]any, error) {
	flat, err := json.Marshal(map[string]any{
		"video_id": videoID, "video_id_type": 0, "device_level": 4,
		"need_all_video_definition": true, "need_mp4_align": false,
		"use_os_player": false, "video_platform": 1024, "source": 4, "from_video_id": "",
	})
	if err != nil {
		return nil, err
	}
	return downloader.hongguoPostModel(ctx, "https://"+host+hongguoSingleModelPath, flat, deviceID, installID)
}

// hongguoPostModel gzip 请求体 + V5 签名发送模型请求。
func (downloader *Downloader) hongguoPostModel(ctx context.Context, address string, raw []byte, deviceID, installID string) (map[string]any, error) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(raw); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	payload := compressed.Bytes()
	attempts := 3
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		query := hongguoPlaybackQuery(deviceID, installID)
		signedURL, headers, err := hongguoV5Sign(address, query, payload, time.Now())
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, signedURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		request.Header.Set("User-Agent", "okhttp/4.12.0")
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Content-Encoding", "gzip")
		response, err := downloader.doPreparedCatalogRequest(request, 20*time.Second, nil)
		if err != nil {
			lastErr = err
			var backoff *requestBackoff
			if errors.As(err, &backoff) || ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		content, readErr := io.ReadAll(io.LimitReader(response.Body, providerMaxBodyBytes+1))
		response.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if response.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf(" App 接口 HTTP %d", response.StatusCode)
			if response.StatusCode >= 400 && response.StatusCode < 500 {
				return nil, lastErr
			}
			continue
		}
		if len(content) == 0 {
			return nil, errHongguoEmptyPlaybackBody
		}
		if len(content) > providerMaxBodyBytes {
			lastErr = errors.New(" App 响应超出大小限制")
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.UseNumber()
		var result map[string]any
		if err := decoder.Decode(&result); err != nil {
			lastErr = errors.New(" App 接口返回格式异常")
			continue
		}
		return result, nil
	}
	if lastErr == nil {
		lastErr = errors.New(" App 接口未返回有效数据")
	}
	return nil, lastErr
}

func parseHongguoAppVideoModel(result map[string]any, videoID string) (providerMedia, error) {
	data := nestedMap(result, "data")
	if len(data) == 0 {
		return providerMedia{}, errors.New(" App 未返回所请求分集的播放信息")
	}
	if entry := nestedMap(data, videoID); len(entry) > 0 {
		data = entry
	}
	model, _ := data["video_model"].(map[string]any)
	if encoded, ok := data["video_model"].(string); ok && encoded != "" {
		if decoded, err := decodeHongguoBase64(encoded); err == nil && len(decoded) > 0 {
			encoded = string(decoded)
		}
		decoder := json.NewDecoder(strings.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&model); err != nil || decoder.Decode(new(any)) != io.EOF {
			return providerMedia{}, errors.New(" App 播放信息格式异常")
		}
	}
	if len(model) == 0 {
		if rows := anyList(data["video_list"]); len(rows) > 0 {
			model = map[string]any{
				"video_list":     data["video_list"],
				"video_duration": data["video_duration"],
				"duration":       data["duration"],
			}
		}
	}
	return selectHongguoAppMedia(model)
}

func parseHongguoAppPreloadMedia(result map[string]any, videoID string) (providerMedia, error) {
	// long: 批量响应可能包含多集，必须只读取请求分集的条目，禁止回退到第一项而产生串集。
	data := nestedMap(result, "data", videoID)
	if len(data) == 0 {
		return providerMedia{}, errors.New(" App 未返回所请求分集的播放信息")
	}
	model, _ := data["video_model"].(map[string]any)
	if encoded, ok := data["video_model"].(string); ok {
		decoder := json.NewDecoder(strings.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&model); err != nil || decoder.Decode(new(any)) != io.EOF {
			return providerMedia{}, errors.New(" App 播放信息格式异常")
		}
	}
	return selectHongguoAppMedia(model)
}

func selectHongguoAppMedia(model map[string]any) (providerMedia, error) {
	variants := anyList(model["video_list"])
	if rows, ok := model["video_list"].(map[string]any); ok && len(variants) == 0 {
		keys := make([]string, 0, len(rows))
		for key := range rows {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			variants = append(variants, rows[key])
		}
	}
	duration, _ := strconv.ParseFloat(mapString(model, "video_duration", "duration"), 64)
	var selected providerMedia
	bestQuality := -1
	var keyErr error
	choices := make(map[int]providerMedia)
	scores := make(map[int]int)
	for _, row := range variants {
		variant, _ := row.(map[string]any)
		meta := nestedMap(variant, "video_meta")
		codec := strings.ToLower(mapString(meta, "codec_type"))
		if codec == "bytevc2" || strings.Contains(strings.ToLower(mapString(variant, "gear_des_key")), "bytevc2") {
			continue
		}
		address := mapString(variant, "main_url")
		if len(address) > 8192 || !isProviderHTTPMediaURL(address) {
			continue
		}
		media := providerMedia{URL: address, Referer: "https://novel.snssdk.com/", Duration: time.Duration(duration * float64(time.Second)), VideoCodec: codec}
		encryption := nestedMap(variant, "encrypt_info")
		spade := mapString(encryption, "spade_a")
		if spade != "" || encryption["encrypt"] == true || mapString(encryption, "encryption_method") == "cenc-aes-ctr" {
			var err error
			media.CENCKey, err = hongguoContentKey(spade)
			if err != nil {
				keyErr = err
				continue
			}
		}
		height, _ := strconv.Atoi(mapString(meta, "vheight"))
		if definition, err := strconv.Atoi(hongguoQualityNumber.FindString(mapString(meta, "definition"))); err == nil && definition > 0 {
			height = definition
		} else if width, _ := strconv.Atoi(mapString(meta, "vwidth")); width > 0 && (height == 0 || width < height) {
			height = width
		}
		media.Quality = height
		quality := height * 10
		if codec == "h264" || codec == "avc1" {
			quality++
		}
		if previous, exists := scores[height]; !exists || quality > previous {
			choices[height], scores[height] = media, quality
		}
		if selected.URL == "" || quality > bestQuality {
			selected, bestQuality = media, quality
		}
	}
	if selected.URL != "" {
		for _, media := range choices {
			selected.Variants = append(selected.Variants, media)
		}
		sort.Slice(selected.Variants, func(i, j int) bool { return selected.Variants[i].Quality > selected.Variants[j].Quality })
		return selected, nil
	}
	if keyErr != nil {
		return providerMedia{}, fmt.Errorf(" App 媒体密钥不可用: %w", keyErr)
	}
	return providerMedia{}, fmt.Errorf(" App 未返回兼容的媒体：%w，已跳过不支持的编码", errHongguoNoCompatibleMedia)
}

// hongguoOpenCommonParams 保留供 bookapi 兜底使用。
func hongguoOpenCommonParams(deviceID, installID, versionCode string) string {
	versionName := "6.5.5.32"
	if versionCode == "74232" {
		versionName = "7.4.2.32"
	} else if versionCode == "73532" {
		versionName = "7.3.5.32"
	}
	if len(deviceID) < 6 {
		deviceID = "1234567890123456"
	}
	if len(installID) < 6 {
		installID = "1234567890123456"
	}
	return "iid=" + installID + "&device_id=" + deviceID +
		"&ac=wifi&channel=hongguo_baidu_pz_kaiping0105_android" +
		"&aid=8662&app_name=novelread&version_code=" + versionCode + "&version_name=" + versionName +
		"&device_platform=android&os=android&ssmix=a&device_type=Redmi+Note+8+Pro&device_brand=Redmi" +
		"&language=zh&os_api=36&os_version=16&manifest_version_code=" + versionCode +
		"&resolution=1080*2198&dpi=440&update_version_code=" + versionCode + "&pv_player=" + versionCode + "&gender=2" +
		"&need_personal_recommend=1&player_so_load=1&is_android_pad_screen=0&host_abi=arm64-v8a" +
		"&dragon_device_type=phone&rom_version=BP4A.251205.006+release-keys&compliance_status=0" +
		"&cdid=1f1d14b3-8c25-4733-9f6b-2fdc01640081"
}

// resolveHongguoBookapiMedia 安卓 bookapi 取流（无签名），作为视频模型接口的兜底。
func (downloader *Downloader) resolveHongguoBookapiMedia(ctx context.Context, videoID string) (providerMedia, error) {
	client := downloader.hongguoClient()
	client.mu.Lock()
	deviceID, installID := client.state.DeviceID, client.state.InstallID
	client.mu.Unlock()
	query := hongguoOpenCommonParams(deviceID, installID, "74232") +
		"&video_id=" + videoID + "&video_platform=1024&need_all_video_definition=1"
	address := "https://api5-normal-sinfonlinec.fqnovel.com/reading/bookapi/video_tab/multi_video_model/v/?" + query
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return providerMedia{}, err
	}
	response, err := downloader.doCatalogRequestWithTimeout(request, 25*time.Second)
	if err != nil {
		return providerMedia{}, err
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, providerMaxBodyBytes+1))
	if err != nil || response.StatusCode != http.StatusOK || len(content) == 0 {
		return providerMedia{}, errors.New(" App bookapi 取流失败")
	}
	var result map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(content)))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return providerMedia{}, errors.New(" App bookapi 响应异常")
	}
	models := nestedMap(result, "data", "video_model_data")
	entry := nestedMap(models, videoID)
	model := entry["video_model"]
	var parsed map[string]any
	switch value := model.(type) {
	case map[string]any:
		parsed = value
	case string:
		if value == "" {
			return providerMedia{}, errors.New(" App bookapi 未返回播放信息")
		}
		if decoded, decErr := decodeHongguoBase64(value); decErr == nil && len(decoded) > 0 {
			value = string(decoded)
		}
		inner := json.NewDecoder(strings.NewReader(value))
		inner.UseNumber()
		if err := inner.Decode(&parsed); err != nil {
			return providerMedia{}, errors.New(" App bookapi 播放信息异常")
		}
	default:
		return providerMedia{}, errors.New(" App bookapi 未返回播放信息")
	}
	return selectHongguoAppMedia(parsed)
}
