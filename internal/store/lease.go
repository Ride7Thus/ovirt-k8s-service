package store

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Lease makes one instance of the service the active controller. The holder renews it every
// fifth of its time and stops working after four fifths without a renewal, before another
// instance may take over. The clock of the database counts, not the ones of the hosts.
type Lease struct {
	Store  *Store
	Logger *logrus.Logger
	// Holder names this instance, differently at each start
	Holder string
	TTL    time.Duration
}

// Run waits for the lease and calls work while this instance holds it, again and again until
// ctx is done. The context of work ends when the lease is lost; work must return then, and only
// after that the lease is given up or asked for again.
func (l *Lease) Run(ctx context.Context, work func(context.Context)) {
	ticker := time.NewTicker(l.TTL / 5)
	defer ticker.Stop()
	for {
		start := time.Now()
		held, err := l.acquire(ctx, start.Add(l.TTL))
		if err != nil && ctx.Err() == nil {
			l.Logger.WithError(err).Warn("the controller lease cannot be asked for")
		}
		if held {
			l.Logger.WithField("holder", l.Holder).Info("this instance is the active controller")
			l.hold(ctx, start, ticker, work)
			l.Logger.WithField("holder", l.Holder).Info("this instance is not the active controller any more")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// hold runs work until it returns, ctx is done or the lease, last renewed at renewed, is lost.
func (l *Lease) hold(ctx context.Context, renewed time.Time, ticker *time.Ticker, work func(context.Context)) {
	working, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		work(working)
	}()
	defer func() {
		stop()
		<-done
		l.release(ctx)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
		}
		start, deadline := time.Now(), renewed.Add(l.TTL/5*4)
		held, err := l.acquire(ctx, deadline)
		switch {
		case held:
			renewed = start
		case err == nil:
			l.Logger.Warn("another instance has taken the controller lease")
			return
		case ctx.Err() != nil:
			return
		case !time.Now().Before(deadline):
			l.Logger.WithError(err).Warn("the controller lease was not renewed in time")
			return
		default:
			l.Logger.WithError(err).Warn("the controller lease was not renewed, trying again")
		}
	}
}

// acquire takes the lease, or renews it when this instance has it.
func (l *Lease) acquire(ctx context.Context, deadline time.Time) (bool, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	result := l.Store.db.WithContext(ctx).Model(&controllerLease{}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"holder", "expires_at"}),
		Where: clause.Where{Exprs: []clause.Expression{
			gorm.Expr("controller_lease.holder = excluded.holder OR controller_lease.expires_at <= now()"),
		}},
	}).Create(map[string]any{
		"id": 1, "holder": l.Holder,
		"expires_at": gorm.Expr("now() + ? * interval '1 microsecond'", l.TTL.Microseconds()),
	})
	// no row when another instance holds it
	return result.RowsAffected == 1, result.Error
}

// release lets another instance take over at once. It does nothing when one has already.
func (l *Lease) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(l.TTL, 5*time.Second))
	defer cancel()
	err := l.Store.db.WithContext(ctx).Model(&controllerLease{}).
		Where("holder = ?", l.Holder).Update("expires_at", gorm.Expr("now()")).Error
	if err != nil {
		l.Logger.WithError(err).Warn("the controller lease was not given up, it expires by itself")
	}
}

// ControllerActive tells whether an instance of the service, this one or another, holds the lease.
func (s *Store) ControllerActive(ctx context.Context) (bool, error) {
	var active int64
	err := s.db.WithContext(ctx).Model(&controllerLease{}).Where("expires_at > now()").Count(&active).Error
	return active > 0, err
}
