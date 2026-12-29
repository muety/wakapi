package repositories

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type KeyValueRepository struct {
	BaseRepository
}

func NewKeyValueRepository(db *gorm.DB) *KeyValueRepository {
	return &KeyValueRepository{BaseRepository: NewBaseRepository(db)}
}

func (r *KeyValueRepository) GetAll() ([]*models.KeyStringValue, error) {
	var keyValues []*models.KeyStringValue
	if err := r.db.Find(&keyValues).Error; err != nil {
		return nil, err
	}
	return keyValues, nil
}

func (r *KeyValueRepository) GetString(key string) (*models.KeyStringValue, error) {
	kv := &models.KeyStringValue{}
	if err := r.db.
		Where(&models.KeyStringValue{Key: key}).
		First(&kv).Error; err != nil {
		return nil, err
	}

	return kv, nil
}

func (r *KeyValueRepository) Search(like string) ([]*models.KeyStringValue, error) {
	var keyValues []*models.KeyStringValue
	if err := r.db.Table("key_string_values").
		Where(utils.QuoteSql(r.db, "%s like ?", "key"), like).
		Find(&keyValues).
		Error; err != nil {
		return nil, err
	}
	return keyValues, nil
}

func (r *KeyValueRepository) PutString(kv *models.KeyStringValue) error {
	result := r.db.
		Clauses(clause.OnConflict{
			UpdateAll: true,
		}).
		Where(&models.KeyStringValue{Key: kv.Key}).
		Assign(kv).
		Create(kv)

	if err := result.Error; err != nil {
		return err
	}

	return nil
}

func (r *KeyValueRepository) DeleteString(key string) error {
	return r.DeleteStringTx(key, r.db)
}

func (r *KeyValueRepository) DeleteStringTx(key string, tx *gorm.DB) error {
	result := tx.Delete(&models.KeyStringValue{}, &models.KeyStringValue{Key: key})

	if err := result.Error; err != nil {
		return err
	}
	if result.RowsAffected != 1 {
		return errors.New("nothing deleted")
	}

	return nil
}

func (r *KeyValueRepository) DeleteWildcard(pattern string) error {
	return r.DeleteWildcardTx(pattern, r.db)
}

func (r *KeyValueRepository) DeleteWildcardTx(pattern string, tx *gorm.DB) error {
	return tx.
		Where(utils.QuoteSql(r.db, "%s like ? escape '!'", "key"), strings.ReplaceAll(escapeLike(pattern), "*", "%")).
		Delete(&models.KeyStringValue{}).Error
}

func (r *KeyValueRepository) DeleteByPrefixTx(prefix string, tx *gorm.DB) error {
	return tx.
		Where(utils.QuoteSql(r.db, "SUBSTR(%s, 1, ?) = ?", "key"), utf8.RuneCountInString(prefix), prefix). // sql starts with 1 as first index
		Delete(&models.KeyStringValue{}).Error
}

// ReplaceKeyPrefix will search for key-value pairs whose key starts with prefixOld and replace it with prefixNew instead.
func (r *KeyValueRepository) ReplaceKeyPrefix(prefixOld, prefixNew string) error {
	keyCol := utils.QuoteSql(r.db, "%s", "key")
	prefixLen := utf8.RuneCountInString(prefixOld)

	var newKeyExpr string
	if dialector := r.db.Dialector.Name(); dialector == "mysql" || dialector == "postgres" {
		newKeyExpr = fmt.Sprintf("CONCAT(?, SUBSTR(%s, ?))", keyCol)
	} else {
		newKeyExpr = fmt.Sprintf("? || SUBSTR(%s, ?)", keyCol)
	}

	return r.db.Exec(
		fmt.Sprintf(
			"UPDATE key_string_values SET %s = %s WHERE SUBSTR(%s, 1, ?) = ?",
			keyCol, newKeyExpr, keyCol,
		),
		prefixNew, prefixLen+1, prefixLen, prefixOld,
	).Error
}

func escapeLike(value string) string {
	// https://dev.mysql.com/doc/refman/8.4/en/string-comparison-functions.html#operator_like
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(value)
}
