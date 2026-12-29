package rdb

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/config"
	logger2 "github.com/linyu-im/linyu-server/linyu-common/pkg/logger"
	"go.uber.org/zap"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 保留短时突发后的空闲连接供下一轮复用，低负载时自动释放。
// 空闲上限不限制正在使用的连接数，避免让其他业务排队等待。
func configureMySQLPool(pool *sql.DB) {
	pool.SetMaxIdleConns(16)
	pool.SetConnMaxIdleTime(3 * time.Minute)
}

func mysqlDSN(c config.MysqlRdbConfig) string {
	// 沿用参数绑定，由驱动按 utf8mb4 处理参数，减少短语句单独预处理的往返。
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=True&loc=Local&interpolateParams=true",
		c.User, c.Password, c.Host, c.Port, c.Database)
}

func NewCreateMysqlDB() *gorm.DB {
	db, err := gorm.Open(mysql.Open(mysqlDSN(config.C.Rdb.MysqlRdb)), &gorm.Config{})
	if err != nil {
		panic("failed to connect mysql database: " + err.Error())
	}
	db.Logger.LogMode(logger.Warn)
	pool, err := db.DB()
	if err != nil {
		panic("failed to access mysql connection pool: " + err.Error())
	}
	configureMySQLPool(pool)
	return db
}

func MysqlMigrate(MysqlDB *gorm.DB, models []interface{}) error {
	for _, m := range models {
		comment := ""
		if tc, ok := m.(interface{ TableComment() string }); ok {
			comment = tc.TableComment()
		}
		if err := MysqlDB.Set("gorm:table_options", "COMMENT='"+comment+"'").AutoMigrate(m); err != nil {
			return err
		}
		if tc, ok := m.(interface{ TableInit(db *gorm.DB) error }); ok {
			err := tc.TableInit(MysqlDB)
			if err != nil {
				logger2.Log.Error("[MysqlMigrate] 数据初始化失败:", zap.Error(err))
			}
		}
	}
	return nil
}
