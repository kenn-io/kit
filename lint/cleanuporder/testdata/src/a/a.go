package a

import "testing"

type productionDB struct{}

func (*productionDB) Close()                          {}
func productionWorker(t *testing.T, db *productionDB) { t.Cleanup(func() { _ = db }) }

func productionFunction(t *testing.T) {
	db := &productionDB{}
	productionWorker(t, db)
	defer db.Close()
}
