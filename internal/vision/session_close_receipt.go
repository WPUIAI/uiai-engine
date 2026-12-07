package vision

import "time"

// SessionCloseReceipt records registry removal, not verified profile erasure.
type SessionCloseReceipt struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Reason    string    `json:"reason"`
	Reaped    bool      `json:"reaped"`
	ReapedAt  time.Time `json:"reaped_at"`
	Evidence  string    `json:"evidence"`
	RetryHint string    `json:"retry_hint"`
}

func (sm *SessionManager) CloseCancelledAuth(id string) error {
	return sm.closeSession(id, false, "authentication_cancelled")
}

func (sm *SessionManager) ClosedReceipt(id string) (SessionCloseReceipt, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if id != "" {
		for _, r := range sm.closedReceipts {
			if r.ID == id {
				return r, true
			}
		}
	}
	return SessionCloseReceipt{}, false
}
