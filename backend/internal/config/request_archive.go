package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
)

// RequestArchiveConfig 控制本机归档，零值表示关闭，不改变原有审计策略。
type RequestArchiveConfig struct {
	Enabled        bool    `json:"enabled"`          // 显式开启后才允许持有请求内容。
	Directory      string  `json:"directory"`        // 仅归档使用的私有绝对路径。
	RetentionDays  int     `json:"retention_days"`   // 按服务时区计算，包含当天。
	ExcludeUserIDs []int64 `json:"exclude_user_ids"` // 不采集这些站内用户的任何 Key。
}

// 独立严格解码，防止拼错排除字段、弱类型转换或部分成功导致误存。
func readRequestArchive(raw any) RequestArchiveConfig {
	if raw == nil {
		return RequestArchiveConfig{}
	}
	cfg := RequestArchiveConfig{RetentionDays: 7, ExcludeUserIDs: []int64{}}
	data, err := json.Marshal(raw)
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		err = dec.Decode(&cfg)
	}
	valid := err == nil && cfg.ExcludeUserIDs != nil && cfg.RetentionDays > 0 && (!cfg.Enabled || (filepath.IsAbs(cfg.Directory) && filepath.Clean(cfg.Directory) != "/"))
	for _, id := range cfg.ExcludeUserIDs {
		valid = valid && id > 0
	}
	if !valid {
		slog.Warn("request_archive: invalid configuration, archiving disabled")
		return RequestArchiveConfig{}
	}
	return cfg
}
