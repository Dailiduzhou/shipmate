package internal

import (
	"os"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type Task struct {
	ID    uint
	Title string
}

func MustOpenDB() *gorm.DB {
	dsn := os.Getenv("TODO_DATABASE_URL")
	db, err := gorm.Open(postgres.Open(dsn))
	if err != nil {
		panic(err)
	}
	return db
}

func MigrateSchema(db *gorm.DB) error {
	return db.AutoMigrate(&Task{})
}
