package logic

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cufee/feedlr-yt/internal/api/youtube/lounge"
	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/rs/zerolog/log"
)

var (
	ErrTVOffline      = errors.New("TV is offline")
	ErrInvalidTVVideo = errors.New("invalid TV video or position")
	tvVideoID         = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// TVPlayerStatus describes receiver presence, independently of the persisted
// Lounge transport status shown in settings. It never exposes pairing tokens.
type TVPlayerStatus struct {
	Online     bool   `json:"online"`
	ScreenName string `json:"screenName"`
}

type tvSyncConnection struct {
	ctx     context.Context
	cancel  context.CancelFunc
	session *lounge.Session
	runtime *tvSyncRuntime
	// Serialize explicit handoffs with progress/resume decisions on the stream.
	eventsMu sync.Mutex
}

type tvSyncHandoff struct {
	videoID  string
	position int
	at       time.Time
}

func (s *YouTubeTVSyncService) registerTVConnection(userID string, connection *tvSyncConnection) {
	s.connectionsMu.Lock()
	defer s.connectionsMu.Unlock()
	if connection.ctx.Err() != nil {
		return
	}
	if s.connections == nil {
		s.connections = make(map[string]*tvSyncConnection)
	}
	if previous := s.connections[userID]; previous != nil {
		previous.cancel()
	}
	s.connections[userID] = connection
}

// A nil connection removes any current session (disable/unpair). A specific
// connection only removes itself, never a replacement installed by a worker.
func (s *YouTubeTVSyncService) removeTVConnection(userID string, connection *tvSyncConnection) {
	s.connectionsMu.Lock()
	defer s.connectionsMu.Unlock()
	current := s.connections[userID]
	if current != nil && (connection == nil || current == connection) {
		current.cancel()
		delete(s.connections, userID)
	}
}

func (s *YouTubeTVSyncService) tvConnectionOnline(connection *tvSyncConnection) bool {
	if connection == nil || connection.ctx.Err() != nil {
		return false
	}
	timeout := s.noEventTimeout
	if timeout <= 0 {
		timeout = tvSyncNoEventTimeout
	}
	connection.runtime.mu.Lock()
	defer connection.runtime.mu.Unlock()
	return connection.runtime.screenOnline && time.Since(connection.runtime.lastEventAt) < timeout
}

func (s *YouTubeTVSyncService) tvConnection(ctx context.Context, userID string) (*tvSyncConnection, string, error) {
	account, err := s.db.GetYouTubeTVSyncAccountByUserID(ctx, userID)
	if database.IsErrNotFound(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !account.SyncEnabled {
		return nil, "", nil
	}
	s.connectionsMu.Lock()
	connection := s.connections[userID]
	s.connectionsMu.Unlock()
	if connection == nil || connection.session.ScreenID != account.ScreenID || !s.tvConnectionOnline(connection) {
		return nil, "", nil
	}
	return connection, account.ScreenName, nil
}

func (s *YouTubeTVSyncService) PlayerStatus(ctx context.Context, userID string) (TVPlayerStatus, error) {
	connection, name, err := s.tvConnection(ctx, userID)
	if err != nil || connection != nil || s.replicas == nil {
		return TVPlayerStatus{Online: connection != nil, ScreenName: name}, err
	}
	// Another replica may hold this account's connection.
	online, err := s.replicas.YouTubeTVReceiverOnline(ctx, userID, tvSyncPresenceFreshness)
	if err != nil || !online {
		return TVPlayerStatus{}, err
	}
	account, err := s.db.GetYouTubeTVSyncAccountByUserID(ctx, userID)
	if err != nil {
		return TVPlayerStatus{}, err
	}
	return TVPlayerStatus{Online: true, ScreenName: account.ScreenName}, nil
}

// SendVideo sends a single video to this user's live receiver. Pairing or
// connecting to Lounge alone is insufficient; a fresh receiver presence event
// must have been observed on the current subscription.
func (s *YouTubeTVSyncService) SendVideo(ctx context.Context, userID, videoID string, position float64) error {
	if !tvVideoID.MatchString(videoID) || math.IsNaN(position) || math.IsInf(position, 0) || position < 0 || position > math.MaxInt32 {
		return ErrInvalidTVVideo
	}
	connection, _, err := s.tvConnection(ctx, userID)
	if err != nil {
		return err
	}
	if connection == nil {
		if s.replicas != nil {
			return s.sendVideoRemote(ctx, userID, videoID, position)
		}
		return ErrTVOffline
	}
	return s.sendVideoLocal(ctx, userID, connection, videoID, position)
}

func (s *YouTubeTVSyncService) sendVideoLocal(ctx context.Context, userID string, connection *tvSyncConnection, videoID string, position float64) error {
	ctx, cancel := context.WithTimeout(ctx, tvSyncCommandWait)
	defer cancel()
	stop := context.AfterFunc(connection.ctx, cancel)
	defer stop()
	connection.eventsMu.Lock()
	defer connection.eventsMu.Unlock()
	if !s.tvConnectionOnline(connection) {
		return ErrTVOffline
	}
	if err := s.lounge.PlayVideo(ctx, connection.session, videoID, position); err != nil {
		if errors.Is(err, lounge.ErrAuthExpired) || errors.Is(err, lounge.ErrUnknownSID) || errors.Is(err, lounge.ErrSessionGone) {
			s.removeTVConnection(userID, connection)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	connection.runtime.handoff = &tvSyncHandoff{videoID: strings.Clone(videoID), position: int(position), at: time.Now()}
	return nil
}

// sendVideoRemote asks the replica holding the account's connection to send
// the video, and waits for its answer.
func (s *YouTubeTVSyncService) sendVideoRemote(ctx context.Context, userID, videoID string, position float64) error {
	online, err := s.replicas.YouTubeTVReceiverOnline(ctx, userID, tvSyncPresenceFreshness)
	if err != nil {
		return err
	}
	if !online {
		return ErrTVOffline
	}
	id, err := s.replicas.CreateYouTubeTVCommand(ctx, userID, videoID, position)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, tvSyncCommandWait+5*time.Second)
	defer cancel()
	deadline := time.Now().Add(tvSyncCommandWait)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		status, failure, err := s.replicas.GetYouTubeTVCommand(ctx, id)
		if err != nil {
			return err
		}
		switch status {
		case database.YouTubeTVCommandDone:
			return nil
		case database.YouTubeTVCommandOffline:
			return ErrTVOffline
		case database.YouTubeTVCommandFailed:
			return errors.New(failure)
		case database.YouTubeTVCommandPending:
			if time.Now().After(deadline) {
				// Nobody picked it up; withdraw it so it cannot play later.
				if withdrawn, err := s.replicas.ExpireYouTubeTVCommand(ctx, id); err != nil || withdrawn {
					return ErrTVOffline
				}
			}
		}
	}
}

// RunCommandLoop sends videos requested on other replicas to the TVs whose
// connections this replica holds, until ctx ends.
func (s *YouTubeTVSyncService) RunCommandLoop(ctx context.Context) {
	if s.replicas == nil {
		return
	}
	ctx, done := s.beginTask(ctx)
	if done == nil {
		return
	}
	defer done()
	ticker := time.NewTicker(tvSyncCommandPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.connectionsMu.Lock()
		owned := make([]string, 0, len(s.connections))
		for userID := range s.connections {
			owned = append(owned, userID)
		}
		s.connectionsMu.Unlock()
		if len(owned) == 0 {
			continue
		}
		commands, err := s.replicas.ClaimYouTubeTVCommands(ctx, owned, tvSyncCommandWait)
		if err != nil {
			log.Warn().Err(err).Msg("tv command claim failed")
			continue
		}
		for _, command := range commands {
			s.tasks.Go(func() { s.runCommand(ctx, command) })
		}
	}
}

func (s *YouTubeTVSyncService) runCommand(ctx context.Context, command database.YouTubeTVCommand) {
	status, failure := database.YouTubeTVCommandDone, ""
	connection, _, err := s.tvConnection(ctx, command.UserID)
	switch {
	case err != nil:
		status, failure = database.YouTubeTVCommandFailed, "TV status unavailable"
	case connection == nil:
		status = database.YouTubeTVCommandOffline
	default:
		err = s.sendVideoLocal(ctx, command.UserID, connection, command.VideoID, command.Position)
		if errors.Is(err, ErrTVOffline) {
			status = database.YouTubeTVCommandOffline
		} else if err != nil {
			status, failure = database.YouTubeTVCommandFailed, sanitizeError(err)
		}
	}
	finishCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.replicas.FinishYouTubeTVCommand(finishCtx, command.ID, status, failure); err != nil {
		log.Warn().Err(err).Msg("tv command completion failed")
	}
}
