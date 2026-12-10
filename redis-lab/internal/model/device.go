// Package model 定义设备领域对象。
// 用 GORM tag 映射到 MySQL；同时保留 json tag 便于 Redis 里存 JSON。
package model

// Device 设备基本信息：变更低频，适合「读多写少」的旁路缓存（Cache-Aside）。
type Device struct {
	ID       string `gorm:"primaryKey;size:64" json:"id"`
	Name     string `gorm:"size:128" json:"name"`
	Model    string `gorm:"size:128" json:"model"`
	TenantID string `gorm:"size:64;index" json:"tenant_id"`
	Online   bool   `json:"online"`
	Version  int64  `json:"version"` // 乐观锁版本号
}

func (Device) TableName() string { return "devices" }

// DeviceState 设备状态：变更高频（传感器/心跳上报），适合「写多读少」的写回缓存。
// DeviceID 是主键 → 每个设备只有一行，天然实现「只保留最新状态」。
type DeviceState struct {
	DeviceID  string `gorm:"primaryKey;size:64" json:"device_id"`
	Status    string `gorm:"size:32" json:"status"`
	Value     string `gorm:"size:512" json:"value"`
	Timestamp int64  `json:"timestamp"` // Unix 毫秒
}

func (DeviceState) TableName() string { return "device_states" }
