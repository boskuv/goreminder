package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	errs "github.com/boskuv/goreminder/internal/errors"
	mock_repository "github.com/boskuv/goreminder/internal/mocks/repository"
	"github.com/boskuv/goreminder/internal/models"
	"github.com/boskuv/goreminder/pkg/googlecalendar"
)

type stubSyncLinkRepo struct {
	link    *models.TaskSyncLink
	err     error
	deleted []int64
}

func (s *stubSyncLinkRepo) Create(context.Context, *models.TaskSyncLink) (int64, error) {
	return 0, nil
}
func (s *stubSyncLinkRepo) GetByTaskID(context.Context, int64) (*models.TaskSyncLink, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.link, nil
}
func (s *stubSyncLinkRepo) GetByEvent(context.Context, string, string, string) (*models.TaskSyncLink, error) {
	if s.link != nil {
		return s.link, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	return nil, errs.ErrNotFound
}
func (s *stubSyncLinkRepo) ListByBindingID(context.Context, int64) ([]*models.TaskSyncLink, error) {
	return nil, nil
}
func (s *stubSyncLinkRepo) ListByCalendarIDAndOrigin(context.Context, string, models.TaskSyncLinkOrigin) ([]*models.TaskSyncLink, error) {
	return nil, nil
}
func (s *stubSyncLinkRepo) ListTaskIDsByProvider(context.Context, int64, string) ([]int64, error) {
	return nil, nil
}
func (s *stubSyncLinkRepo) Update(context.Context, *models.TaskSyncLink) error { return nil }
func (s *stubSyncLinkRepo) Delete(_ context.Context, id int64) error {
	s.deleted = append(s.deleted, id)
	return nil
}
func (s *stubSyncLinkRepo) SetSyncEnabled(context.Context, int64, bool) error { return nil }

type stubBindingRepo struct {
	binding     *models.CalendarBinding
	bindings    []*models.CalendarBinding
	updateCalls int
}

func (s *stubBindingRepo) Create(context.Context, *models.CalendarBinding) (int64, error) {
	return 0, nil
}
func (s *stubBindingRepo) GetByID(_ context.Context, id int64) (*models.CalendarBinding, error) {
	if s.binding != nil && s.binding.ID == id {
		return s.binding, nil
	}
	for _, b := range s.bindings {
		if b.ID == id {
			return b, nil
		}
	}
	if s.binding != nil {
		return s.binding, nil
	}
	return nil, errs.ErrNotFound
}
func (s *stubBindingRepo) ListByUserID(context.Context, int64) ([]*models.CalendarBinding, error) {
	if s.bindings != nil {
		return s.bindings, nil
	}
	if s.binding != nil {
		return []*models.CalendarBinding{s.binding}, nil
	}
	return nil, nil
}
func (s *stubBindingRepo) Update(_ context.Context, binding *models.CalendarBinding) error {
	s.updateCalls++
	if binding != nil {
		s.binding = binding
	}
	return nil
}
func (s *stubBindingRepo) SoftDelete(context.Context, int64) error { return nil }
func (s *stubBindingRepo) ListActiveForSync(context.Context) ([]*models.CalendarBinding, error) {
	return nil, nil
}
func (s *stubBindingRepo) ListDueForSync(context.Context, time.Time, int) ([]*models.CalendarBinding, error) {
	return nil, nil
}
func (s *stubBindingRepo) CountByGroupID(context.Context, int64) (int, error) { return 0, nil }
func (s *stubBindingRepo) ClearSyncToken(context.Context, int64) error        { return nil }

type stubOutboxRepo struct {
	kinds []string
}

func (s *stubOutboxRepo) Enqueue(_ context.Context, kind string, _ json.RawMessage) (int64, error) {
	s.kinds = append(s.kinds, kind)
	return int64(len(s.kinds)), nil
}
func (s *stubOutboxRepo) ClaimDue(context.Context, int) ([]*models.SyncOutbox, error) {
	return nil, nil
}
func (s *stubOutboxRepo) MarkDone(context.Context, int64) error { return nil }
func (s *stubOutboxRepo) MarkRetry(context.Context, int64, int, time.Time, string) error {
	return nil
}
func (s *stubOutboxRepo) MarkFailed(context.Context, int64, string) error { return nil }
func (s *stubOutboxRepo) CountPending(context.Context) (int, error)       { return 0, nil }
func (s *stubOutboxRepo) CountByUserID(context.Context, int64) (int, int, int, error) {
	return 0, 0, 0, nil
}

func TestEnqueueExport_DeletedAfterSoftDelete_UsesSyncLink(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(1585)).
		Return(nil, errs.ErrNotFound)

	bindingID := int64(7)
	outbox := &stubOutboxRepo{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			ID:                11,
			TaskID:            1585,
			Origin:            models.TaskSyncLinkOriginExported,
			SyncEnabled:       true,
			CalendarBindingID: &bindingID,
			GoogleEventID:     "evt-1",
			GoogleCalendarID:  "cal-1",
		}},
		bindings: &stubBindingRepo{binding: &models.CalendarBinding{
			ID:        bindingID,
			Direction: models.CalendarBindingDirectionExport,
		}},
		outbox: outbox,
		logger: zerolog.Nop(),
	}

	err := svc.EnqueueExport(context.Background(), 1585, "deleted")
	require.NoError(t, err)
	require.Len(t, outbox.kinds, 1)
	assert.Equal(t, OutboxKindExportDelete, outbox.kinds[0])
}

func TestEnqueueExport_DeletedAfterSoftDelete_ImportOnlyNoEnqueue(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(99)).
		Return(nil, errs.ErrNotFound)

	bindingID := int64(3)
	outbox := &stubOutboxRepo{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			ID:                5,
			TaskID:            99,
			Origin:            models.TaskSyncLinkOriginImported,
			SyncEnabled:       true,
			CalendarBindingID: &bindingID,
		}},
		bindings: &stubBindingRepo{binding: &models.CalendarBinding{
			ID:        bindingID,
			Direction: models.CalendarBindingDirectionImport,
		}},
		outbox: outbox,
		logger: zerolog.Nop(),
	}

	err := svc.EnqueueExport(context.Background(), 99, "deleted")
	require.NoError(t, err)
	assert.Empty(t, outbox.kinds)
}

func TestEnqueueExport_LeaveGroupWithoutOptIn_EnqueuesDelete(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	exportGroup := int64(3)
	bindingID := int64(7)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(42)).
		Return(&models.Task{ID: 42, UserID: 1, GroupID: nil}, nil) // left group

	binding := &models.CalendarBinding{
		ID:        bindingID,
		UserID:    1,
		Direction: models.CalendarBindingDirectionExport,
		GroupID:   &exportGroup,
	}
	outbox := &stubOutboxRepo{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			TaskID:            42,
			Origin:            models.TaskSyncLinkOriginExported,
			SyncEnabled:       true,
			ExportOptIn:       false,
			CalendarBindingID: &bindingID,
		}},
		bindings: &stubBindingRepo{binding: binding, bindings: []*models.CalendarBinding{binding}},
		outbox:   outbox,
		logger:   zerolog.Nop(),
	}

	err := svc.EnqueueExport(context.Background(), 42, "updated")
	require.NoError(t, err)
	require.Len(t, outbox.kinds, 1)
	assert.Equal(t, OutboxKindExportDelete, outbox.kinds[0])
}

func TestEnqueueExport_LeaveGroupWithOptIn_StillUpserts(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	exportGroup := int64(3)
	bindingID := int64(7)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(43)).
		Return(&models.Task{ID: 43, UserID: 1, GroupID: nil}, nil)

	binding := &models.CalendarBinding{
		ID:        bindingID,
		UserID:    1,
		Direction: models.CalendarBindingDirectionExport,
		GroupID:   &exportGroup,
	}
	outbox := &stubOutboxRepo{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			TaskID:            43,
			Origin:            models.TaskSyncLinkOriginExported,
			SyncEnabled:       true,
			ExportOptIn:       true,
			CalendarBindingID: &bindingID,
		}},
		bindings: &stubBindingRepo{binding: binding, bindings: []*models.CalendarBinding{binding}},
		outbox:   outbox,
		logger:   zerolog.Nop(),
	}

	err := svc.EnqueueExport(context.Background(), 43, "updated")
	require.NoError(t, err)
	require.Len(t, outbox.kinds, 1)
	assert.Equal(t, OutboxKindExportUpsert, outbox.kinds[0])
}

type recordingImportedScheduler struct {
	schedules []*models.Task
	deleted   []int64
}

func (s *recordingImportedScheduler) PublishImportedTaskSchedule(_ context.Context, task *models.Task) error {
	if task != nil {
		s.schedules = append(s.schedules, task)
	}
	return nil
}

func (s *recordingImportedScheduler) PublishImportedTaskDelete(_ context.Context, task *models.Task) error {
	if task != nil {
		s.deleted = append(s.deleted, task.ID)
	}
	return nil
}

func TestUpsertImportedEvent_ExportedPastOneShotStaysOpen(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	mru := 4
	localStart := start.Add(24 * time.Hour)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(4023)).
		Return(&models.Task{
			ID:                     4023,
			Title:                  "Тест",
			UserID:                 1,
			StartDate:              localStart,
			Status:                 string(models.TaskStatusRescheduled),
			MessengerRelatedUserID: &mru,
		}, nil)

	scheduler := &recordingImportedScheduler{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			ID:               9,
			TaskID:           4023,
			Origin:           models.TaskSyncLinkOriginExported,
			GoogleCalendarID: "cal",
			GoogleEventID:    "evt",
		}},
		importedScheduler: scheduler,
		logger:            zerolog.Nop(),
	}

	err := svc.upsertImportedEvent(context.Background(), &models.CalendarBinding{
		ID:               1,
		UserID:           1,
		GoogleCalendarID: "cal",
		Direction:        models.CalendarBindingDirectionBoth,
	}, googlecalendar.Event{
		ID:      "evt",
		Summary: "Тест",
		Status:  "confirmed",
		Start:   googlecalendar.EventDateTime{DateTime: &start},
		ETag:    "etag",
		Updated: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Empty(t, scheduler.deleted)
}

func TestUpsertImportedEvent_ImportedPastOneShotStillDone(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	end := start.Add(30 * time.Minute)
	mru := 4
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(4023)).
		Return(&models.Task{
			ID:                     4023,
			Title:                  "Past meeting",
			UserID:                 1,
			StartDate:              start,
			Status:                 string(models.TaskStatusScheduled),
			MessengerRelatedUserID: &mru,
		}, nil)
	tasks.EXPECT().
		UpdateTask(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, updated *models.Task) error {
			assert.Equal(t, string(models.TaskStatusDone), updated.Status)
			require.NotNil(t, updated.FinishDate)
			return nil
		})

	scheduler := &recordingImportedScheduler{}
	svc := &CalendarSyncService{
		tasks: tasks,
		syncLinks: &stubSyncLinkRepo{link: &models.TaskSyncLink{
			ID:               9,
			TaskID:           4023,
			Origin:           models.TaskSyncLinkOriginImported,
			GoogleCalendarID: "cal",
			GoogleEventID:    "evt",
		}},
		importedScheduler: scheduler,
		logger:            zerolog.Nop(),
	}

	err := svc.upsertImportedEvent(context.Background(), &models.CalendarBinding{
		ID:               1,
		UserID:           1,
		GoogleCalendarID: "cal",
		Direction:        models.CalendarBindingDirectionBoth,
	}, googlecalendar.Event{
		ID:      "evt",
		Summary: "Past meeting",
		Status:  "confirmed",
		Start:   googlecalendar.EventDateTime{DateTime: &start},
		End:     googlecalendar.EventDateTime{DateTime: &end},
		ETag:    "etag",
		Updated: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{4023}, scheduler.deleted)
}

func TestUpsertImportedEvent_DeletedExportIsNotRelinked(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(77)).
		Return(nil, errs.ErrNotFound)

	links := &stubSyncLinkRepo{err: errs.ErrNotFound}
	svc := &CalendarSyncService{
		tasks:     tasks,
		syncLinks: links,
		logger:    zerolog.Nop(),
	}
	start := time.Now().UTC().Add(-24 * time.Hour)
	err := svc.upsertImportedEvent(context.Background(), &models.CalendarBinding{
		ID:               1,
		UserID:           1,
		GoogleCalendarID: "cal",
		Direction:        models.CalendarBindingDirectionBoth,
	}, googlecalendar.Event{
		ID:         "evt",
		Summary:    "History",
		Status:     "confirmed",
		Start:      googlecalendar.EventDateTime{DateTime: &start},
		Recurrence: []string{"RRULE:FREQ=DAILY;UNTIL=20261210T090000Z"},
		ExtendedProperties: map[string]string{
			googlecalendar.PrivateExtendedPropertyTaskID: "77",
		},
	})
	require.NoError(t, err)
	assert.Empty(t, links.deleted)
}

func TestUpsertImportedEvent_DeletedExportDropsLeftoverLink(t *testing.T) {
	ctrl := gomock.NewController(t)
	tasks := mock_repository.NewMockTaskRepository(ctrl)
	tasks.EXPECT().
		GetTaskByIDWithoutStatusFilter(gomock.Any(), int64(77)).
		Return(nil, errs.ErrNotFound)

	links := &stubSyncLinkRepo{link: &models.TaskSyncLink{
		ID:               9,
		TaskID:           77,
		Origin:           models.TaskSyncLinkOriginExported,
		GoogleCalendarID: "cal",
		GoogleEventID:    "evt",
	}}
	svc := &CalendarSyncService{
		tasks:     tasks,
		syncLinks: links,
		logger:    zerolog.Nop(),
	}
	start := time.Now().UTC().Add(-24 * time.Hour)
	err := svc.upsertImportedEvent(context.Background(), &models.CalendarBinding{
		ID:               1,
		UserID:           1,
		GoogleCalendarID: "cal",
		Direction:        models.CalendarBindingDirectionBoth,
	}, googlecalendar.Event{
		ID:         "evt",
		Summary:    "History",
		Status:     "confirmed",
		Start:      googlecalendar.EventDateTime{DateTime: &start},
		Recurrence: []string{"RRULE:FREQ=DAILY;UNTIL=20261210T090000Z"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{9}, links.deleted)
}

type recordingCalendarClient struct {
	event   *googlecalendar.Event
	getErr  error
	patched *googlecalendar.Event
	deleted bool
}

func (c *recordingCalendarClient) ListCalendars(context.Context) ([]googlecalendar.Calendar, error) {
	return nil, nil
}
func (c *recordingCalendarClient) GetCalendar(context.Context, string) (*googlecalendar.Calendar, error) {
	return nil, nil
}
func (c *recordingCalendarClient) ListEvents(context.Context, string, googlecalendar.ListEventsOpts) (*googlecalendar.EventListResult, error) {
	return nil, nil
}
func (c *recordingCalendarClient) GetEvent(context.Context, string, string) (*googlecalendar.Event, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	return c.event, nil
}
func (c *recordingCalendarClient) CreateEvent(context.Context, string, *googlecalendar.Event) (*googlecalendar.Event, error) {
	return nil, nil
}
func (c *recordingCalendarClient) PatchEvent(_ context.Context, _, _ string, event *googlecalendar.Event) (*googlecalendar.Event, error) {
	c.patched = event
	return event, nil
}
func (c *recordingCalendarClient) DeleteEvent(context.Context, string, string) error {
	c.deleted = true
	return nil
}

func TestDeleteOrTruncateGoogleEvent(t *testing.T) {
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Minute)
	svc := &CalendarSyncService{}

	t.Run("past instances stay", func(t *testing.T) {
		client := &recordingCalendarClient{event: &googlecalendar.Event{
			ID:         "evt",
			Summary:    "Standup",
			Start:      googlecalendar.EventDateTime{DateTime: &start, TimeZone: "UTC"},
			End:        googlecalendar.EventDateTime{DateTime: &end, TimeZone: "UTC"},
			Recurrence: []string{"RRULE:FREQ=DAILY"},
		}}
		now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
		require.NoError(t, svc.deleteOrTruncateGoogleEvent(context.Background(), client, "cal", "evt", now))
		assert.False(t, client.deleted)
		require.NotNil(t, client.patched)
		assert.Equal(t, "Standup", client.patched.Summary)
		assert.Equal(t, []string{"RRULE:FREQ=DAILY;UNTIL=20261210T090000Z"}, client.patched.Recurrence)
	})

	t.Run("series that has not finished is deleted", func(t *testing.T) {
		future := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
		futureEnd := future.Add(30 * time.Minute)
		client := &recordingCalendarClient{event: &googlecalendar.Event{
			ID:         "evt",
			Summary:    "Standup",
			Start:      googlecalendar.EventDateTime{DateTime: &future},
			End:        googlecalendar.EventDateTime{DateTime: &futureEnd},
			Recurrence: []string{"RRULE:FREQ=DAILY"},
		}}
		now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
		require.NoError(t, svc.deleteOrTruncateGoogleEvent(context.Background(), client, "cal", "evt", now))
		assert.True(t, client.deleted)
		assert.Nil(t, client.patched)
	})

	t.Run("one shot is deleted", func(t *testing.T) {
		client := &recordingCalendarClient{event: &googlecalendar.Event{
			ID:    "evt",
			Start: googlecalendar.EventDateTime{DateTime: &start},
			End:   googlecalendar.EventDateTime{DateTime: &end},
		}}
		require.NoError(t, svc.deleteOrTruncateGoogleEvent(context.Background(), client, "cal", "evt", start.Add(48*time.Hour)))
		assert.True(t, client.deleted)
		assert.Nil(t, client.patched)
	})
}
