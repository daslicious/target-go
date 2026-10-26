package target

import (
	"context"
	"fmt"
	"time"
)

// Open loads the session saved at path (see SaveSession) and returns a client tied to that file.
// Refresh and EnsureFresh then re-read the file first, in case another process renewed the login,
// and save a renewed login back at once. They hold a lock on the file (path + ".lock") meanwhile,
// so programs that share a session file on one machine don't renew with a refresh token another
// has already used up.
func Open(path string, opts ...ClientOption) (*Client, error) {
	session, err := LoadSession(path)
	if err != nil {
		return nil, err
	}
	c := NewClient(session, opts...)
	c.sessionPath = path
	return c, nil
}

// Session returns the client's session. Renewals update it in place.
func (c *Client) Session() *Session { return c.session }

// renewWait is how long past expiry EnsureFresh waits before renewing a token about to expire.
const renewWait = 30 * time.Second

// EnsureFresh makes sure the access token has at least minLeft to run, renewing the login if not,
// and reports whether it renewed it. Target renews only an expired token, so a token with less
// than minLeft left is first waited out (at most minLeft plus 30 s). Renewed tokens last 24 hours.
func (c *Client) EnsureFresh(ctx context.Context, minLeft time.Duration) (bool, error) {
	for {
		unlock, err := c.lockSession(ctx)
		if err != nil {
			return false, err
		}
		if err := c.reload(); err != nil {
			unlock()
			return false, err
		}
		exp, ok := c.session.AccessTokenExpiry()
		left := time.Until(exp)
		if ok && left > minLeft {
			unlock()
			return false, nil
		}
		if ok && left > 0 {
			unlock()
			c.logger.Info("waiting for the Target login to expire before renewing it", "expires", exp.Format(time.RFC3339))
			timer := time.NewTimer(left + renewWait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, ctx.Err()
			case <-timer.C:
			}
			continue // another process may have renewed it meanwhile
		}
		err = c.renewAndSave(ctx)
		unlock()
		if err != nil {
			return false, err
		}
		exp, _ = c.session.AccessTokenExpiry()
		c.logger.Info("renewed Target login", "expires", exp.Format(time.RFC3339))
		return true, nil
	}
}

// renewAndSave renews the login and, for a client made with Open, saves it at once: the old
// refresh token no longer works.
func (c *Client) renewAndSave(ctx context.Context) error {
	if err := c.renew(ctx); err != nil {
		return err
	}
	if c.sessionPath == "" {
		return nil
	}
	if err := SaveSession(c.sessionPath, c.session); err != nil {
		return fmt.Errorf("renewed the Target login but could not save it to %s: %w", c.sessionPath, err)
	}
	return nil
}

// reload re-reads the session file, if the client has one.
func (c *Client) reload() error {
	if c.sessionPath == "" {
		return nil
	}
	saved, err := LoadSession(c.sessionPath)
	if err != nil {
		return err
	}
	if c.session == nil {
		c.session = saved
	} else {
		*c.session = *saved
	}
	return nil
}

// lockSession takes the session file's lock, if the client has a file. The returned func releases it.
func (c *Client) lockSession(ctx context.Context) (func(), error) {
	if c.sessionPath == "" {
		return func() {}, nil
	}
	unlock, err := lockFile(ctx, c.sessionPath+".lock")
	if err != nil {
		return nil, fmt.Errorf("locking the Target session %s: %w", c.sessionPath, err)
	}
	return unlock, nil
}
