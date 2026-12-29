package imports

import (
	"time"

	"github.com/muety/wakapi/models"
)

type ImportStream struct {
	Heartbeats <-chan *models.Heartbeat
	Errors     <-chan error
}

type DataImporter interface {
	Import(*models.User, time.Time, time.Time) (*ImportStream, error)
	ImportAll(*models.User) (*ImportStream, error)
}
