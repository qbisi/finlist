package jellyfin

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/qbisi/finlist/internal/db"
)

const (
	wsWriteWait          = 10 * time.Second
	wsPongWait           = 90 * time.Second
	wsPingPeriod         = 45 * time.Second
	wsMaxMessageSize     = 64 * 1024
	wsForceKeepAliveSecs = 60
)

type wsEnvelope struct {
	MessageType string `json:"MessageType"`
	MessageId   string `json:"MessageId,omitempty"`
	Data        any    `json:"Data,omitempty"`
}

type wsIncoming struct {
	MessageType string          `json:"MessageType"`
	Data        json.RawMessage `json:"Data,omitempty"`
}

type userDataChangeInfo struct {
	UserId       string            `json:"UserId"`
	UserDataList []UserItemDataDto `json:"UserDataList"`
}

type libraryUpdateInfo struct {
	FoldersAddedTo     []string `json:"FoldersAddedTo"`
	FoldersRemovedFrom []string `json:"FoldersRemovedFrom"`
	ItemsAdded         []string `json:"ItemsAdded"`
	ItemsRemoved       []string `json:"ItemsRemoved"`
	ItemsUpdated       []string `json:"ItemsUpdated"`
	CollectionFolders  []string `json:"CollectionFolders"`
}

type wsClient struct {
	hub      *WSHub
	conn     *websocket.Conn
	userID   string
	deviceID string
	send     chan []byte
	closeMu  sync.Mutex
	closed   bool
}

func (c *wsClient) enqueue(msg []byte) {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.send <- msg:
	default:
		// Drop message for slow consumer instead of blocking broadcast callers.
	}
}

func (c *wsClient) shutdown() {
	c.closeMu.Lock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
	c.closeMu.Unlock()
	_ = c.conn.Close()
}

// WSHub manages active Jellyfin /socket WebSocket connections and broadcasts events.
type WSHub struct {
	mu       sync.RWMutex
	clients  map[*wsClient]struct{}
	closed   bool
	upgrader websocket.Upgrader
}

func newWSHub() *WSHub {
	return &WSHub{
		clients: make(map[*wsClient]struct{}),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
	}
}

func (h *WSHub) register(c *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.clients[c] = struct{}{}
	return true
}

func (h *WSHub) unregister(c *wsClient) {
	h.mu.Lock()
	_, ok := h.clients[c]
	if ok {
		delete(h.clients, c)
	}
	h.mu.Unlock()
	c.shutdown()
}

// Close closes all active WebSocket connections.
func (h *WSHub) Close() {
	h.mu.Lock()
	h.closed = true
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
		delete(h.clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		c.shutdown()
	}
}

// BroadcastUserDataChanged pushes a Jellyfin UserDataChanged message to all
// connected WebSocket clients belonging to userID.
func (h *WSHub) BroadcastUserDataChanged(userID string, dto UserItemDataDto) {
	uid := db.NormalizeID(userID)
	payload, err := json.Marshal(wsEnvelope{
		MessageType: "UserDataChanged",
		MessageId:   db.NewID(),
		Data: userDataChangeInfo{
			UserId:       uid,
			UserDataList: []UserItemDataDto{dto},
		},
	})
	if err != nil {
		return
	}

	h.mu.RLock()
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		if c.userID == uid {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.enqueue(payload)
	}
}

// BroadcastLibraryChanged pushes a Jellyfin LibraryChanged message to all connected clients.
func (h *WSHub) BroadcastLibraryChanged(added, updated, removed []string) {
	if added == nil {
		added = []string{}
	}
	if updated == nil {
		updated = []string{}
	}
	if removed == nil {
		removed = []string{}
	}
	payload, err := json.Marshal(wsEnvelope{
		MessageType: "LibraryChanged",
		MessageId:   db.NewID(),
		Data: libraryUpdateInfo{
			FoldersAddedTo:     []string{},
			FoldersRemovedFrom: []string{},
			ItemsAdded:         added,
			ItemsRemoved:       removed,
			ItemsUpdated:       updated,
			CollectionFolders:  []string{},
		},
	})
	if err != nil {
		return
	}

	h.mu.RLock()
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.enqueue(payload)
	}
}

// BroadcastScanProgress pushes a FinlistScanProgress message to all connected clients.
func (h *WSHub) BroadcastScanProgress(status any) {
	payload, err := json.Marshal(wsEnvelope{
		MessageType: "FinlistScanProgress",
		MessageId:   db.NewID(),
		Data:        status,
	})
	if err != nil {
		return
	}

	h.mu.RLock()
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.enqueue(payload)
	}
}

// NotifyScanProgress broadcasts a FinlistScanProgress WebSocket event to connected clients.
func (s *Server) NotifyScanProgress(status any) {
	if s != nil && s.hub != nil {
		s.hub.BroadcastScanProgress(status)
	}
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	sess, user, info, err := s.authenticateRequest(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	deviceID := info.DeviceID
	if deviceID == "" {
		deviceID = sess.DeviceID
	}

	conn, err := s.hub.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	client := &wsClient{
		hub:      s.hub,
		conn:     conn,
		userID:   db.NormalizeID(user.ID),
		deviceID: deviceID,
		send:     make(chan []byte, 64),
	}
	if !s.hub.register(client) {
		_ = conn.Close()
		return
	}

	// Send initial ForceKeepAlive immediately upon connection (expected by jellyfin-vue & Findroid).
	if initMsg, err := json.Marshal(wsEnvelope{
		MessageType: "ForceKeepAlive",
		MessageId:   db.NewID(),
		Data:        wsForceKeepAliveSecs,
	}); err == nil {
		client.enqueue(initMsg)
	}

	go client.writePump()
	client.readPump()
}

func (c *wsClient) readPump() {
	defer c.hub.unregister(c)

	c.conn.SetReadLimit(wsMaxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(wsPongWait))

		var msg wsIncoming
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.MessageType {
		case "KeepAlive":
			if reply, err := json.Marshal(wsEnvelope{
				MessageType: "KeepAlive",
				MessageId:   db.NewID(),
			}); err == nil {
				c.enqueue(reply)
			}
		case "SessionsStart", "SessionsStop",
			"ActivityLogEntryStart", "ActivityLogEntryStop",
			"ScheduledTasksInfoStart", "ScheduledTasksInfoStop":
			// Acknowledged silently; finlist does not stream server admin task feeds.
		}
	}
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		c.hub.unregister(c)
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
