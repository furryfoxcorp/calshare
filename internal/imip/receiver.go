package imip

import (
	"bytes"
	"context"
	"log/slog"
	"net/mail"
	"strconv"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

// IMAPConfig describes the mailbox that receives iMIP replies.
type IMAPConfig struct {
	Host            string
	Port            int
	User            string
	Pass            string
	TLS             string // implicit, starttls, none
	Folder          string
	PollInterval    time.Duration
	ProcessedFolder string
}

// Receiver polls an IMAP mailbox for iTIP replies and applies them.
type Receiver struct {
	db     *storage.DB
	cfg    IMAPConfig
	logger *slog.Logger
}

// NewReceiver builds an IMAP receiver.
func NewReceiver(db *storage.DB, cfg IMAPConfig, logger *slog.Logger) *Receiver {
	if cfg.Folder == "" {
		cfg.Folder = "INBOX"
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 60 * time.Second
	}
	return &Receiver{db: db, cfg: cfg, logger: logger}
}

// Run polls the mailbox until ctx is cancelled.
func (r *Receiver) Run(ctx context.Context) {
	if r.cfg.Host == "" {
		return
	}
	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if err := r.poll(ctx); err != nil {
			r.logger.Warn("imap poll", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Receiver) dial() (*imapclient.Client, error) {
	addr := r.cfg.Host + ":" + strconv.Itoa(r.cfg.Port)
	switch r.cfg.TLS {
	case "none":
		return imapclient.DialInsecure(addr, nil)
	case "starttls":
		return imapclient.DialStartTLS(addr, nil)
	default:
		return imapclient.DialTLS(addr, nil)
	}
}

func (r *Receiver) poll(ctx context.Context) error {
	client, err := r.dial()
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.Login(r.cfg.User, r.cfg.Pass).Wait(); err != nil {
		return err
	}
	defer client.Logout().Wait()

	if _, err := client.Select(r.cfg.Folder, nil).Wait(); err != nil {
		return err
	}

	searchData, err := client.UIDSearch(&imap.SearchCriteria{
		NotFlag: []imap.Flag{imap.FlagSeen},
	}, nil).Wait()
	if err != nil {
		return err
	}
	uids := searchData.AllUIDs()
	if len(uids) == 0 {
		return nil
	}

	bodySection := &imap.FetchItemBodySection{}
	for _, uid := range uids {
		set := imap.UIDSetNum(uid)
		msgs, err := client.Fetch(set, &imap.FetchOptions{
			BodySection: []*imap.FetchItemBodySection{bodySection},
		}).Collect()
		if err != nil || len(msgs) == 0 {
			continue
		}
		raw := msgs[0].FindBodySection(bodySection)
		if raw == nil {
			// The message exists but carries no body section: there is nothing
			// to process and a refetch will never yield one. Retire it like a
			// processed message instead of re-polling it forever.
			markHandled(imapFlagger{client}, set, r.cfg.ProcessedFolder, r.logger)
			continue
		}
		if r.process(ctx, raw) {
			markHandled(imapFlagger{client}, set, r.cfg.ProcessedFolder, r.logger)
		}
	}
	return nil
}

// messageFlagger abstracts the two ways a handled message is retired from the
// polled folder, so the move-or-mark-seen fallback logic is testable without a
// live IMAP server.
type messageFlagger interface {
	Move(set imap.UIDSet, folder string) error
	MarkSeen(set imap.UIDSet) error
}

// imapFlagger adapts a live IMAP client to messageFlagger.
type imapFlagger struct{ c *imapclient.Client }

func (f imapFlagger) Move(set imap.UIDSet, folder string) error {
	_, err := f.c.Move(set, folder).Wait()
	return err
}

func (f imapFlagger) MarkSeen(set imap.UIDSet) error {
	return f.c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close()
}

// markHandled retires a processed message from the polled folder. When a
// processed folder is configured it moves the message there; if that move fails
// it falls back to flagging the message Seen (and logs the failure) so an
// un-moved message is not left unflagged and therefore refetched and
// reprocessed on every poll.
func markHandled(f messageFlagger, set imap.UIDSet, processedFolder string, logger *slog.Logger) {
	if processedFolder != "" {
		if err := f.Move(set, processedFolder); err != nil {
			logger.Warn("imap move to processed folder failed; marking seen instead",
				"err", err, "folder", processedFolder)
			if serr := f.MarkSeen(set); serr != nil {
				logger.Warn("imap mark seen failed after move failure", "err", serr)
			}
		}
		return
	}
	if err := f.MarkSeen(set); err != nil {
		logger.Warn("imap mark seen failed", "err", err)
	}
}

// process applies one raw message and reports whether it was terminally
// handled (so the caller can retire it). A false result means a transient
// failure: the message must stay unretired so the next poll retries it.
func (r *Receiver) process(ctx context.Context, raw []byte) bool {
	messageID := ""
	if msg, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
		messageID = msg.Header.Get("Message-ID")
	}
	if messageID != "" {
		if seen, _ := r.db.IMIPProcessed(ctx, messageID); seen {
			return true
		}
	}
	outcome, uid, err := ApplyReply(ctx, r.db, raw)
	if err != nil {
		r.logger.Warn("imip reply failed; will retry", "err", err)
		return false
	}
	if messageID != "" {
		_ = r.db.MarkIMIPInbound(ctx, messageID, uid, outcome)
	}
	if outcome == OutcomeApplied {
		r.logger.Info("imip reply applied", "uid", uid)
	}
	return true
}
