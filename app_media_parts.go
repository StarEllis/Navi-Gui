package main

import (
	"navi-desktop/model"
	"navi-desktop/service"

	"gorm.io/gorm"
)

// MediaPart 是分段片里的一段，详情页用它把「切换文件」里的文件对回各自的影片记录。
type MediaPart struct {
	ID       string `json:"id"`
	FilePath string `json:"file_path"`
	Order    int    `json:"order"`
}

// hiddenMediaPartCondition 让海报墙只露出第 1 段；第 1 段不在了，其余段照常显示。
const hiddenMediaPartCondition = `NOT (COALESCE(media.stack_order, 0) > 1 AND COALESCE(media.stack_group, '') <> '' AND EXISTS (
	SELECT 1 FROM media AS part_one
	WHERE part_one.library_id = media.library_id
	  AND part_one.stack_group = media.stack_group
	  AND part_one.stack_order = 1
	  AND part_one.deleted_at IS NULL))`

// GetMediaParts 返回同一部分段片的全部分段（按段号排好）；不是分段片返回空。
func (a *App) GetMediaParts(mediaID string) ([]MediaPart, error) {
	media, err := a.repos.Media.FindByID(mediaID)
	if err != nil {
		return nil, err
	}
	parts := []MediaPart{}
	if media.StackGroup == "" {
		return parts, nil
	}
	err = a.db.Model(&model.Media{}).
		Select("id, file_path, stack_order AS \"order\"").
		Where("library_id = ? AND stack_group = ? AND stack_order > 0", media.LibraryID, media.StackGroup).
		Order("stack_order ASC").
		Scan(&parts).Error
	if err != nil || len(parts) < 2 {
		return []MediaPart{}, err
	}
	return parts, nil
}

// regroupAllMediaParts 对每个媒体库重新判断分段片。
func (a *App) regroupAllMediaParts() error {
	var libraryIDs []string
	if err := a.db.Model(&model.Media{}).Distinct("library_id").Pluck("library_id", &libraryIDs).Error; err != nil {
		return err
	}
	for _, libraryID := range libraryIDs {
		if err := a.regroupMediaParts(libraryID); err != nil {
			return err
		}
	}
	return nil
}

// regroupMediaParts 按「同文件夹 + 同番号 + 分段标记」重写一个库的 stack_group / stack_order，
// 只改结果有变化的行。
func (a *App) regroupMediaParts(libraryID string) error {
	type partRow struct {
		ID         string
		Code       string
		FilePath   string
		StackGroup string
		StackOrder int
	}
	var rows []partRow
	err := a.db.Model(&model.Media{}).
		Select("id, COALESCE(code, '') AS code, file_path, COALESCE(stack_group, '') AS stack_group, COALESCE(stack_order, 0) AS stack_order").
		Where("library_id = ? AND media_type = ?", libraryID, "movie").
		Scan(&rows).Error
	if err != nil {
		return err
	}

	candidates := make([]service.MediaPartCandidate, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, service.MediaPartCandidate{ID: row.ID, Code: row.Code, FilePath: row.FilePath})
	}
	assigned := service.AssignMediaParts(candidates)

	return a.db.Transaction(func(tx *gorm.DB) error {
		for _, row := range rows {
			want := assigned[row.ID]
			if row.StackGroup == want.Group && row.StackOrder == want.Order {
				continue
			}
			if err := tx.Model(&model.Media{}).Where("id = ?", row.ID).
				UpdateColumns(map[string]interface{}{"stack_group": want.Group, "stack_order": want.Order}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
