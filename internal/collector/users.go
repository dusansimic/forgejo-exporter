package collector

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	recentLoginWindow = 30 * 24 * time.Hour
	recentLoginLabel  = "30d"
)

var (
	userAccountsDesc = prometheus.NewDesc(
		namespace+"_user_accounts",
		"Number of user accounts, without organizations. Each account is in one state.",
		[]string{"state"}, nil,
	)
	usersRecentLoginDesc = prometheus.NewDesc(
		namespace+"_users_recent_login",
		"Number of user accounts with a sign-in in the window before the last read.",
		[]string{"window"}, nil,
	)
	users2FADesc = prometheus.NewDesc(
		namespace+"_users_2fa_enabled",
		"Number of user accounts with two-factor authentication. Absent before Forgejo 17.",
		nil, nil,
	)
)

// userNumbers is what the collector keeps of the user list. It has no names.
type userNumbers struct {
	active, inactive, prohibited, recentLogin int
}

// countUsers puts each account into one state. An account that must not sign in
// is "prohibited", also if it is not activated. Of the others, an account that is
// not activated is "inactive".
func countUsers(users []forgejo.User, now time.Time) userNumbers {
	var n userNumbers
	for _, user := range users {
		switch {
		case user.ProhibitLogin:
			n.prohibited++
		case !user.Active:
			n.inactive++
		default:
			n.active++
		}
		if !user.LastLogin.IsZero() && now.Sub(user.LastLogin.Time) <= recentLoginWindow {
			n.recentLogin++
		}
	}
	return n
}

// Users is the background collector for numbers of user accounts.
type Users struct {
	client   BackgroundClient
	list     *sharedList[forgejo.User]
	interval time.Duration

	mu        sync.Mutex
	numbers   aged[userNumbers]
	twoFactor aged[int64]
}

// NewUsers makes the users collector.
func NewUsers(shared *Shared, interval time.Duration) *Users {
	return &Users{client: shared.client, list: shared.users, interval: interval}
}

// Name implements Background.
func (*Users) Name() string { return "users" }

// Interval implements Background.
func (u *Users) Interval() time.Duration { return u.interval }

// Pass implements Background. The user list and the number of users with 2FA do
// not depend on each other, so one can fail alone.
func (u *Users) Pass(ctx context.Context) error {
	users, _, listErr := u.list.get(ctx)
	if listErr == nil {
		numbers := countUsers(users, time.Now())
		u.mu.Lock()
		u.numbers = readNow(numbers)
		u.mu.Unlock()
	}
	return errors.Join(listErr, u.countTwoFactor(ctx))
}

func (u *Users) countTwoFactor(ctx context.Context) error {
	n, err := u.client.CountUsersWith2FA(ctx)
	var value aged[int64]
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		// This version cannot count them. The metric stays absent.
	case err != nil:
		return fmt.Errorf("count the users with 2FA: %w", err)
	default:
		value = readNow(n)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.twoFactor = value
	return nil
}

// Describe implements prometheus.Collector.
func (*Users) Describe(ch chan<- *prometheus.Desc) {
	ch <- userAccountsDesc
	ch <- usersRecentLoginDesc
	ch <- users2FADesc
}

// Collect implements prometheus.Collector.
func (u *Users) Collect(ch chan<- prometheus.Metric) {
	u.mu.Lock()
	defer u.mu.Unlock()

	// Old data must not look new.
	maxAge := staleIntervals * u.interval
	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	if u.numbers.current(maxAge) {
		n := u.numbers.value
		gauge(userAccountsDesc, float64(n.active), "active")
		gauge(userAccountsDesc, float64(n.inactive), "inactive")
		gauge(userAccountsDesc, float64(n.prohibited), "prohibited")
		gauge(usersRecentLoginDesc, float64(n.recentLogin), recentLoginLabel)
	}
	if u.twoFactor.current(maxAge) {
		gauge(users2FADesc, float64(u.twoFactor.value))
	}
}
