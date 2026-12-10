// Package db 真实 MySQL 访问层（GORM）。
// 两个表：devices（设备基本信息，低频写）、device_states（状态，高频 upsert）。
package db

import (
	"fmt"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"redislab/internal/model"
)

// Store 包装 GORM，暴露面试样例需要的几个操作。
type Store struct {
	DB *gorm.DB
}

// Open 连接 MySQL 并自动建表。
// dsn 形如 lab:lab123456@tcp(192.168.1.4:3306)/devicelab?charset=utf8mb4&parseTime=True&loc=Local
func Open(dsn string) (*Store, error) {
	gdb, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("连接 MySQL 失败: %w", err)
	}
	if err := gdb.AutoMigrate(&model.Device{}, &model.DeviceState{}); err != nil {
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	return &Store{DB: gdb}, nil
}

// GetDevice 回源查询：SELECT * FROM devices WHERE id = ?
func (s *Store) GetDevice(id string) (model.Device, error) {
	var dev model.Device
	err := s.DB.Where("id = ?", id).First(&dev).Error
	return dev, err
}

// UpdateDevice 写库：更新基本信息，用 version 做乐观锁防止并发覆盖。
func (s *Store) UpdateDevice(dev model.Device) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		var old model.Device
		if err := tx.Where("id = ?", dev.ID).First(&old).Error; err != nil {
			return err
		}
		if dev.Version <= old.Version {
			return fmt.Errorf("version conflict: got %d, current %d", dev.Version, old.Version)
		}
		return tx.Model(&model.Device{}).Where("id = ?", dev.ID).
			Updates(map[string]any{
				"name": dev.Name, "model": dev.Model, "tenant_id": dev.TenantID,
				"online": dev.Online, "version": dev.Version,
			}).Error
	})
}

// UpsertStates 批量写状态：INSERT ... ON DUPLICATE KEY UPDATE。
// 乱序保护在调用方（worker 合并时已按 timestamp 取最新），这里只做覆盖写。
// 一次写 N 条只产生 1 次 SQL 往返——这是批量合并的核心收益。
func (s *Store) UpsertStates(states []model.DeviceState) error {
	if len(states) == 0 {
		return nil
	}
	return s.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "device_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"status", "value", "timestamp"}),
	}).CreateInBatches(&states, 1000).Error
}

// GetState 查询某设备最新状态（演示用）。
func (s *Store) GetState(deviceID string) (model.DeviceState, error) {
	var st model.DeviceState
	err := s.DB.Where("device_id = ?", deviceID).First(&st).Error
	return st, err
}

// SeedDevice 初始化一条设备记录（演示用，忽略已存在）。
func (s *Store) SeedDevice(dev model.Device) error {
	return s.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&dev).Error
}

// NowMillis 统一时间源。
func NowMillis() int64 { return time.Now().UnixMilli() }
