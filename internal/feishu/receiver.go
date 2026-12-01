package feishu

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// Receiver listens on Feishu's official WebSocket long connection and forwards raw event payloads.
type Receiver struct {
	appID                  string
	appSecret              string
	dataDir                string
	enableDocumentComments bool
	logger                 *slog.Logger
	onEvent                func(ctx context.Context, raw []byte) error
}

// NewReceiver creates a single-instance WebSocket receiver guarded by a file lock on app_id.
func NewReceiver(appID, appSecret, dataDir string, enableDocumentComments bool, logger *slog.Logger, onEvent func(ctx context.Context, raw []byte) error) *Receiver {
	if logger == nil {
		logger = slog.Default()
	}
	return &Receiver{
		appID:                  appID,
		appSecret:              appSecret,
		dataDir:                dataDir,
		enableDocumentComments: enableDocumentComments,
		logger:                 logger,
		onEvent:                onEvent,
	}
}

// Start acquires the per-AppID receiver lock and runs the Feishu WebSocket client until ctx is canceled.
func (r *Receiver) Start(ctx context.Context) error {
	if err := os.MkdirAll(r.dataDir, 0o700); err != nil {
		return err
	}
	lockPath := filepath.Join(r.dataDir, r.appID+".receiver.lock")
	lock := flock.New(lockPath)
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("feishu_receiver_already_running: another instance holds lock " + lockPath)
	}
	defer func() { _ = lock.Unlock() }()

	d := dispatcher.NewEventDispatcher("", "")
	slogger := sdkLogger{log: r.logger}
	d.Config.Logger = slogger
	d.OnCustomizedEvent("im.message.receive_v1", func(ctx context.Context, event *larkevent.EventReq) error {
		if event == nil {
			return nil
		}
		return r.onEvent(ctx, event.Body)
	})
	if r.enableDocumentComments {
		d.OnCustomizedEvent("drive.notice.comment_add_v1", func(ctx context.Context, event *larkevent.EventReq) error {
			if event == nil {
				return nil
			}
			return r.onEvent(ctx, event.Body)
		})
	}

	client := larkws.NewClient(
		r.appID,
		r.appSecret,
		larkws.WithEventHandler(d),
		larkws.WithLogger(slogger),
		larkws.WithAutoReconnect(true),
	)
	r.logger.InfoContext(ctx, "feishu_ws_starting", "app_id", r.appID, "comments_enabled", r.enableDocumentComments)
	return client.Start(ctx)
}
