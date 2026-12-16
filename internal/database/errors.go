package database

import "go.laravel.com/db"

func IsErrNotFound(err error) bool {
	return db.IsNotFound(err)
}
