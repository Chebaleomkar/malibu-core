// Package billingtest gives tests of other packages a billing database.
package billingtest

import (
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil/sqlitetest"
)

// MigratedPath returns the path of a new database that already has the request
// log and billing schemas. Open it with requestlog.OpenStore and
// billing.NewStore as usual.
var MigratedPath = sqlitetest.MigratedPath(func(path string) error {
	requests, err := requestlog.OpenStore(path)
	if err != nil {
		return err
	}
	if _, err := billing.NewStore(requests.DB()); err != nil {
		_ = requests.Close()
		return err
	}
	return requests.Close()
})
