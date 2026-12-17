package mocks

import (
	"github.com/stretchr/testify/mock"

	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/utils"
)

type LeaderboardServiceMock struct {
	mock.Mock
}

func (m *LeaderboardServiceMock) GetDefaultScope() *models.IntervalKey {
	args := m.Called()
	return args.Get(0).(*models.IntervalKey)
}

func (m *LeaderboardServiceMock) CountUsers(isValidOnly bool) (int64, error) {
	args := m.Called(isValidOnly)
	return args.Get(0).(int64), args.Error(1)
}

func (m *LeaderboardServiceMock) GetByInterval(interval *models.IntervalKey, params *utils.PageParams, isValidOnly bool) (models.Leaderboard, error) {
	args := m.Called(interval, params, isValidOnly)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(models.Leaderboard), args.Error(1)
}

func (m *LeaderboardServiceMock) GetByIntervalAndUser(interval *models.IntervalKey, userId string, isValidOnly bool) (models.Leaderboard, error) {
	args := m.Called(interval, userId, isValidOnly)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(models.Leaderboard), args.Error(1)
}

func (m *LeaderboardServiceMock) GetAggregatedByInterval(interval *models.IntervalKey, by *uint8, params *utils.PageParams, isValidOnly bool) (models.Leaderboard, error) {
	args := m.Called(interval, by, params, isValidOnly)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(models.Leaderboard), args.Error(1)
}

func (m *LeaderboardServiceMock) GetAggregatedByIntervalAndUser(interval *models.IntervalKey, userId string, by *uint8, isValidOnly bool) (models.Leaderboard, error) {
	args := m.Called(interval, userId, by, isValidOnly)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(models.Leaderboard), args.Error(1)
}

func (m *LeaderboardServiceMock) Schedule() {
	panic("implement me")
}

func (m *LeaderboardServiceMock) ComputeLeaderboard(users []*models.User, interval *models.IntervalKey, by []uint8) error {
	panic("implement me")
}

func (m *LeaderboardServiceMock) ExistsAnyByUser(userId string) (bool, error) {
	panic("implement me")
}

func (m *LeaderboardServiceMock) GenerateByUser(user *models.User, interval *models.IntervalKey) (*models.LeaderboardItem, error) {
	panic("implement me")
}

func (m *LeaderboardServiceMock) GenerateAggregatedByUser(user *models.User, interval *models.IntervalKey, by uint8) ([]*models.LeaderboardItem, error) {
	panic("implement me")
}
