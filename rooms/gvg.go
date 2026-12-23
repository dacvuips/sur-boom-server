package main

// Đấu Bang Hội (NPC "Báo danh PVP Bang Hội" ở sảnh): phòng 2 hội, mỗi bên tối đa gvgSideMax người, trận chạy ở worldd
// (chế độ "guild", scripts/world/modes/guild_mode.gd), mỗi trận một bản đồ riêng không có máy.
//
//	client -> rooms : {"t":"gvg_sub"} / {"t":"gvg_unsub"}     mở / đóng bảng báo danh: nhận danh sách phòng
//	                  {"t":"gvg_create"}                      hội trưởng lập phòng (thành chủ phòng, bên 0)
//	                  {"t":"gvg_join","code"}                 hội trưởng hội khác vào bên còn trống
//	                  {"t":"gvg_invite","tos":[id...]}        hội trưởng mời thành viên hội mình (đang online, đang rảnh)
//	                  {"t":"gvg_answer","ok":b,"busy"?:b}     thành viên trả lời (busy = máy tự báo đang trong trận)
//	                  {"t":"gvg_kick","to":id}                chủ phòng đuổi hội trưởng bên kia = cả bên kia ra;
//	                                                          hội trưởng đuổi một người bên mình
//	                  {"t":"gvg_leave"}  {"t":"gvg_start"}    (start: chủ phòng, đủ 2 hội)
//	rooms -> client : {"t":"gvg_list","rooms":[...]}  {"t":"gvg_room","room":{...}}  {"t":"gvg_out","reason"}
//	                  {"t":"gvg_invite","code","name","guild","foe"}  {"t":"gvg_invited","ids":[...],"skipped":n}
//	                  {"t":"gvg_answered","id","name","reason": joined|refused|busy|timeout}
//	                  {"t":"gvg_go"} (vào trận: máy gửi world_join mode "guild")  {"t":"gvg_over","win","score","names"}
//	rooms -> worldd : gvg_new {mid, guilds}  gvg_forfeit {mid, side}  gvg_close {mid}
//	worldd -> rooms : gvg_over {mid, win, score:[a,b], sec}
//
// Luật phòng (kiểm ở server, không tin máy người chơi):
//   - Chỉ hội trưởng lập / vào phòng; thành viên chỉ vào bằng lời mời của hội trưởng mình.
//   - Đủ 2 hội thì không hội nào khác vào được. Một hội chỉ ở một phòng.
//   - Hội trưởng ra (bấm rời, bị đuổi, mất kết nối) thì cả bên đó ra theo. Chủ phòng ra thì hội còn lại thành chủ phòng.
//   - Đang đấu: không đuổi, không mời, không vào thêm. Một bên bỏ hết thì bên kia thắng.
//
// Thứ tự khoá: GvgRelay.mu -> WorldRelay.mu -> Hub.mu.

import (
	"context"
	"encoding/json"
	"log"
	"strconv"
	"sync"
	"time"
)

const (
	gvgSideMax   = 20
	gvgInviteTTL = 30 * time.Second
	gvgInviteGap = 8 * time.Second // không mời lại cùng một người dồn dập
	gvgMinSec    = 60              // trận ngắn hơn (bỏ cuộc ngay) không cộng điểm hội: tránh cày điểm
	gvgPtsChunk  = 16              // server tài khoản nhận tối đa 16 người mỗi lần cộng điểm
)

var (
	errNotMaster   codeErr = "not_master"
	errNoGuild     codeErr = "no_guild"
	errGuildDown   codeErr = "guild_server_down"
	errGuildInRoom codeErr = "guild_in_room"
	errSameGuild   codeErr = "same_guild"
	errNoFoe       codeErr = "no_foe"
)

// guildWho: hội của một tài khoản (server tài khoản, /internal/guild/who).
type guildWho struct {
	ID   int64           `json:"id"`
	Gid  int64           `json:"gid"`
	Name string          `json:"name"`
	Mark json.RawMessage `json:"mark"`
	Role string          `json:"role"`
}

// GuildDirectory: tra hội của nhiều tài khoản (người không có hội thì không có trong kết quả).
type GuildDirectory interface {
	Who(ctx context.Context, ids []int64) (map[int64]guildWho, error)
}

func (g *accountGuild) Who(ctx context.Context, ids []int64) (map[int64]guildWho, error) {
	var out struct {
		Members []guildWho `json:"members"`
	}
	if err := g.post(ctx, "/internal/guild/who", map[string]any{"ids": ids}, &out); err != nil {
		return nil, err
	}
	m := map[int64]guildWho{}
	for _, w := range out.Members {
		m[w.ID] = w
	}
	return m, nil
}

type gvgSide struct {
	gid     int64
	name    string
	mark    json.RawMessage
	members []*Session // [0] = hội trưởng
}

type gvgRoom struct {
	code    string
	sides   [2]*gvgSide
	host    *gvgSide // bên của chủ phòng
	playing bool
	mid     string         // mã trận đang đấu
	joined  map[int64]bool // ai đã thật sự vào trận (điểm hội)
}

type gvgInvite struct {
	room *gvgRoom
	side *gvgSide
	from *Session
	at   time.Time
}

type GvgRelay struct {
	hub    *Hub
	world  *WorldRelay
	dir    GuildDirectory
	mu     sync.Mutex
	rooms  map[string]*gvgRoom
	of     map[*Session]*gvgRoom
	watch  map[*Session]bool
	pend   map[*Session]*gvgInvite
	asked  map[int64]time.Time
	seq    int
	now    func() time.Time
	points func(mid string, pts map[int64]int) // tùy chọn: cộng điểm hội (gọi trong goroutine riêng)
}

func NewGvgRelay(h *Hub, w *WorldRelay, dir GuildDirectory) *GvgRelay {
	r := &GvgRelay{hub: h, world: w, dir: dir, rooms: map[string]*gvgRoom{}, of: map[*Session]*gvgRoom{},
		watch: map[*Session]bool{}, pend: map[*Session]*gvgInvite{}, asked: map[int64]time.Time{}, now: time.Now}
	w.gvg = r
	return r
}

// ---------------------------------------------------------------- hub: một phiên ở phòng thường HOẶC phòng hội

func (h *Hub) enterGvg(s *Session, code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return errNotFound
	}
	if s.Room != nil || s.gvg != "" {
		return errInRoom
	}
	s.gvg = code
	h.hallDirty = true
	return nil
}

func (h *Hub) exitGvg(s *Session) {
	h.mu.Lock()
	s.gvg = ""
	h.hallDirty = true
	h.mu.Unlock()
}

// idle: đang rảnh ở sảnh (không ở phòng thường, không ở phòng hội).
func (h *Hub) idle(s *Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[s.ID] == s && s.Room == nil && s.gvg == ""
}

func (h *Hub) freshCode() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return "G" + h.newCodeLocked()
}

// ---------------------------------------------------------------- tin vào

func (r *GvgRelay) Dispatch(s *Session, typ string, m inMsg) (bool, error) {
	switch typ {
	case "gvg_sub":
		r.mu.Lock()
		r.watch[s] = true
		r.hub.Send(s, r.listLocked())
		if room := r.of[s]; room != nil {
			r.hub.Send(s, r.stateLocked(room))
		}
		r.mu.Unlock()
		return true, nil
	case "gvg_unsub":
		r.mu.Lock()
		delete(r.watch, s)
		r.mu.Unlock()
		return true, nil
	case "gvg_create":
		return true, r.Create(s)
	case "gvg_join":
		return true, r.Join(s, m.Code)
	case "gvg_invite":
		return true, r.Invite(s, m.Tos)
	case "gvg_answer":
		return true, r.Answer(s, m.OK, m.Busy)
	case "gvg_kick":
		return true, r.Kick(s, m.To)
	case "gvg_leave":
		return true, r.LeaveRoom(s)
	case "gvg_start":
		return true, r.Start(s)
	}
	return false, nil
}

func (r *GvgRelay) lookup(ids ...int64) (map[int64]guildWho, error) {
	if r.dir == nil {
		return nil, errGuildDown
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.dir.Who(ctx, ids)
}

// master: hội mà s đang làm hội trưởng.
func (r *GvgRelay) master(s *Session) (guildWho, error) {
	who, err := r.lookup(s.ID)
	if err != nil {
		return guildWho{}, err
	}
	w, ok := who[s.ID]
	if !ok {
		return w, errNoGuild
	}
	if w.Role != "master" {
		return w, errNotMaster
	}
	return w, nil
}

func (r *GvgRelay) guildBusyLocked(gid int64) bool {
	for _, room := range r.rooms {
		for _, sd := range room.sides {
			if sd != nil && sd.gid == gid {
				return true
			}
		}
	}
	return false
}

func (r *GvgRelay) Create(s *Session) error {
	w, err := r.master(s)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.guildBusyLocked(w.Gid) {
		return errGuildInRoom
	}
	if r.world.in(s) {
		return errInRoom
	}
	code := r.hub.freshCode()
	for r.rooms[code] != nil {
		code = r.hub.freshCode()
	}
	if err := r.hub.enterGvg(s, code); err != nil {
		return err
	}
	side := &gvgSide{gid: w.Gid, name: w.Name, mark: w.Mark, members: []*Session{s}}
	room := &gvgRoom{code: code, host: side}
	room.sides[0] = side
	r.rooms[code] = room
	r.of[s] = room
	delete(r.pend, s)
	r.changedLocked(room)
	return nil
}

func (r *GvgRelay) Join(s *Session, code string) error {
	w, err := r.master(s)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	room := r.rooms[code]
	if room == nil {
		return errNotFound
	}
	for _, sd := range room.sides {
		if sd != nil && sd.gid == w.Gid {
			return errSameGuild
		}
	}
	if room.playing {
		return errPlaying
	}
	at := -1
	for i, sd := range room.sides {
		if sd == nil {
			at = i
		}
	}
	if at < 0 { // đã đủ 2 hội trưởng
		return errFull
	}
	if r.guildBusyLocked(w.Gid) {
		return errGuildInRoom
	}
	if r.world.in(s) {
		return errInRoom
	}
	if err := r.hub.enterGvg(s, code); err != nil {
		return err
	}
	room.sides[at] = &gvgSide{gid: w.Gid, name: w.Name, mark: w.Mark, members: []*Session{s}}
	r.of[s] = room
	delete(r.pend, s)
	r.changedLocked(room)
	return nil
}

func (room *gvgRoom) sideOf(s *Session) (int, *gvgSide) {
	for i, sd := range room.sides {
		if sd == nil {
			continue
		}
		for _, m := range sd.members {
			if m == s {
				return i, sd
			}
		}
	}
	return -1, nil
}

func (room *gvgRoom) foeName(sd *gvgSide) string {
	for _, o := range room.sides {
		if o != nil && o != sd {
			return o.name
		}
	}
	return ""
}

// mySideLocked: phòng + bên mà s làm hội trưởng; phòng phải đang chờ.
func (r *GvgRelay) mySideLocked(s *Session) (*gvgRoom, *gvgSide, error) {
	room := r.of[s]
	if room == nil {
		return nil, nil, errNotInRoom
	}
	_, sd := room.sideOf(s)
	if sd == nil || sd.members[0] != s {
		return nil, nil, errNotMaster
	}
	if room.playing {
		return nil, nil, errPlaying
	}
	return room, sd, nil
}

// Invite: mời nhiều thành viên một lần. Ai không mời được (ngoại tuyến, đang bận, vừa mời) thì bỏ qua và đếm lại.
func (r *GvgRelay) Invite(s *Session, tos []int64) error {
	if len(tos) == 0 || len(tos) > 500 {
		return errBadInput
	}
	r.mu.Lock()
	_, _, err := r.mySideLocked(s)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	who, err := r.lookup(tos...)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	room, sd, err := r.mySideLocked(s)
	if err != nil {
		return err
	}
	if len(sd.members) >= gvgSideMax {
		return errFull
	}
	r.sweepLocked()
	now := r.now()
	ids, busy, skipped := []int64{}, []int64{}, 0
	seen := map[int64]bool{}
	for _, id := range tos {
		if id == s.ID || seen[id] {
			continue
		}
		seen[id] = true
		o := r.hub.online(id)
		last, ok := r.asked[id]
		if w, in := who[id]; !in || w.Gid != sd.gid || o == nil || !r.hub.idle(o) || r.world.in(o) ||
			r.pend[o] != nil || (ok && now.Sub(last) < gvgInviteGap) {
			if in && w.Gid == sd.gid && o != nil && (!r.hub.idle(o) || r.world.in(o)) {
				busy = append(busy, id) // online nhưng đang ở phòng khác / trong trận
			}
			skipped++
			continue
		}
		r.pend[o] = &gvgInvite{room: room, side: sd, from: s, at: now}
		r.asked[id] = now
		ids = append(ids, id)
		r.hub.Send(o, map[string]any{"t": "gvg_invite", "code": room.code, "name": s.Name, "guild": sd.name, "foe": room.foeName(sd)})
	}
	r.hub.Send(s, map[string]any{"t": "gvg_invited", "ids": ids, "busy": busy, "skipped": skipped})
	return nil
}

func (r *GvgRelay) Answer(s *Session, ok, busy bool) error {
	r.mu.Lock()
	r.sweepLocked()
	inv := r.pend[s]
	delete(r.pend, s)
	r.mu.Unlock()
	if inv == nil {
		return errNoInvite
	}
	if !ok {
		reason := "refused"
		if busy {
			reason = "busy"
		}
		r.hub.Send(inv.from, map[string]any{"t": "gvg_answered", "id": s.ID, "name": s.Name, "reason": reason})
		return nil
	}
	who, err := r.lookup(s.ID)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	room, sd := inv.room, inv.side
	if r.rooms[room.code] != room || (room.sides[0] != sd && room.sides[1] != sd) {
		return errNotFound // phòng đã giải tán / hội mình đã ra
	}
	if who[s.ID].Gid != sd.gid {
		return errNoGuild
	}
	if room.playing {
		return errPlaying
	}
	if len(sd.members) >= gvgSideMax {
		return errFull
	}
	if r.world.in(s) {
		return errInRoom
	}
	if err := r.hub.enterGvg(s, room.code); err != nil {
		return err
	}
	sd.members = append(sd.members, s)
	r.of[s] = room
	r.hub.Send(inv.from, map[string]any{"t": "gvg_answered", "id": s.ID, "name": s.Name, "reason": "joined"})
	r.changedLocked(room)
	return nil
}

func (r *GvgRelay) Kick(s *Session, to int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	room, sd, err := r.mySideLocked(s)
	if err != nil {
		return err
	}
	if to == s.ID {
		return errBadInput
	}
	for i, m := range sd.members { // người bên mình
		if i > 0 && m.ID == to {
			r.dropOneLocked(room, m, "kicked")
			r.changedLocked(room)
			return nil
		}
	}
	for i, o := range room.sides { // hội trưởng bên kia: cả bên kia ra
		if o != nil && o != sd && o.members[0].ID == to {
			if room.host != sd {
				return errNotHost
			}
			r.dropSideLocked(room, i, "side_kicked")
			r.changedLocked(room)
			return nil
		}
	}
	return errNotFound
}

func (r *GvgRelay) LeaveRoom(s *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.of[s] == nil {
		return errNotInRoom
	}
	r.leaveLocked(s)
	return nil
}

// Leave: phiên ngắt kết nối.
func (r *GvgRelay) Leave(s *Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.watch, s)
	delete(r.pend, s)
	r.leaveLocked(s)
}

func (r *GvgRelay) leaveLocked(s *Session) {
	room := r.of[s]
	if room == nil {
		return
	}
	i, sd := room.sideOf(s)
	if sd.members[0] == s {
		r.dropSideLocked(room, i, "master_left")
	} else {
		r.dropOneLocked(room, s, "left")
	}
	r.changedLocked(room)
}

// dropOneLocked gỡ một người khỏi phòng (và khỏi trận).
func (r *GvgRelay) dropOneLocked(room *gvgRoom, s *Session, reason string) {
	_, sd := room.sideOf(s)
	if sd == nil {
		return
	}
	keep := []*Session{}
	for _, m := range sd.members {
		if m != s {
			keep = append(keep, m)
		}
	}
	sd.members = keep
	r.outLocked(s, reason)
}

func (r *GvgRelay) outLocked(s *Session, reason string) {
	delete(r.of, s)
	r.hub.exitGvg(s)
	r.world.Leave(s)
	r.hub.sendIfLive(s, map[string]any{"t": "gvg_out", "reason": reason})
}

// dropSideLocked: cả một bên ra. Đang đấu thì bên đó bị xử thua.
func (r *GvgRelay) dropSideLocked(room *gvgRoom, i int, reason string) {
	sd := room.sides[i]
	room.sides[i] = nil
	for k, m := range sd.members {
		why := reason
		if k == 0 && reason == "master_left" {
			why = "left"
		}
		r.outLocked(m, why)
	}
	for o, inv := range r.pend { // lời mời đang chờ của bên vừa ra
		if inv.side == sd {
			delete(r.pend, o)
			r.hub.sendIfLive(o, map[string]any{"t": "gvg_invite_end"})
		}
	}
	other := room.sides[1-i]
	if other == nil {
		delete(r.rooms, room.code)
		if room.playing {
			r.world.engine(map[string]any{"t": "gvg_close", "mid": room.mid})
		}
		return
	}
	room.host = other
	if room.playing {
		r.world.engine(map[string]any{"t": "gvg_forfeit", "mid": room.mid, "side": i})
	}
}

// Start: chủ phòng bắt đầu. Kiểm lại hội của mọi người (có thể đã bị đuổi khỏi hội / nhường chức trong lúc chờ).
func (r *GvgRelay) Start(s *Session) error {
	check := func() (*gvgRoom, error) {
		room, sd, err := r.mySideLocked(s)
		if err != nil {
			return nil, err
		}
		if room.host != sd {
			return nil, errNotHost
		}
		if room.sides[0] == nil || room.sides[1] == nil {
			return nil, errNoFoe
		}
		return room, nil
	}
	r.mu.Lock()
	room, err := check()
	ids := []int64{}
	if err == nil {
		for _, m := range room.all() {
			ids = append(ids, m.ID)
		}
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	who, err := r.lookup(ids...)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if room, err = check(); err != nil {
		return err
	}
	asked := map[int64]bool{}
	for _, id := range ids {
		asked[id] = true
	}
	changed, lost := false, false
	for i, sd := range room.sides {
		m := sd.members[0]
		if w := who[m.ID]; asked[m.ID] && (w.Gid != sd.gid || w.Role != "master") {
			r.dropSideLocked(room, i, "not_member")
			lost = true
			if r.rooms[room.code] == nil {
				break
			}
			continue
		}
		for _, m := range append([]*Session(nil), sd.members[1:]...) {
			if asked[m.ID] && who[m.ID].Gid != sd.gid {
				r.dropOneLocked(room, m, "not_member")
				changed = true
			}
		}
	}
	if lost {
		r.changedLocked(room)
		return errNoFoe
	}
	r.seq++
	mid := room.code + "-" + strconv.Itoa(r.seq) + "@" + runNonce
	guilds := []map[string]any{}
	for _, sd := range room.sides {
		guilds = append(guilds, map[string]any{"gid": sd.gid, "name": sd.name, "mark": sd.mark})
	}
	if err := r.world.engine(map[string]any{"t": "gvg_new", "mid": mid, "guilds": guilds}); err != nil {
		if changed {
			r.changedLocked(room)
		}
		return err
	}
	room.playing, room.mid, room.joined = true, mid, map[int64]bool{}
	r.changedLocked(room)
	for _, m := range room.all() {
		r.hub.sendIfLive(m, map[string]any{"t": "gvg_go"})
	}
	return nil
}

func (room *gvgRoom) all() []*Session {
	out := []*Session{}
	for _, sd := range room.sides {
		if sd != nil {
			out = append(out, sd.members...)
		}
	}
	return out
}

// joinInfo: world_join của s có hợp lệ với phòng hội không. mode "guild" chỉ vào được khi phòng mình đang đấu;
// đang ở phòng hội thì không vào bản đồ khác. Trả mã trận ("" = chế độ thường), bên, có phải hội trưởng.
func (r *GvgRelay) joinInfo(s *Session, mode string) (string, int, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	room := r.of[s]
	if mode != "guild" {
		if room != nil {
			return "", 0, false, errInRoom
		}
		return "", 0, false, nil
	}
	if room == nil {
		return "", 0, false, errNotInRoom
	}
	if !room.playing {
		return "", 0, false, errNotInWorld
	}
	i, sd := room.sideOf(s)
	room.joined[s.ID] = true
	return room.mid, i, sd.members[0] == s, nil
}

// Over: worldd báo trận xong. Mọi người còn trong phòng về phòng chờ.
func (r *GvgRelay) Over(mid string, win int, score []int, sec int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var room *gvgRoom
	for _, x := range r.rooms {
		if x.playing && x.mid == mid {
			room = x
		}
	}
	if room == nil {
		return
	}
	pts := map[int64]int{}
	for i, sd := range room.sides {
		if sd == nil {
			continue
		}
		for _, m := range sd.members {
			if room.joined[m.ID] {
				pts[m.ID] = guildPtsPlay
				if i == win {
					pts[m.ID] = guildPtsWin
				}
			}
		}
	}
	r.endLocked(room, map[string]any{"t": "gvg_over", "win": win, "score": score})
	if r.points != nil && sec >= gvgMinSec && len(pts) > 0 {
		go r.givePoints(mid, pts)
	}
}

func (r *GvgRelay) givePoints(mid string, pts map[int64]int) {
	part, n := map[int64]int{}, 0
	for id, p := range pts {
		part[id] = p
		if len(part) == gvgPtsChunk {
			r.points(mid+"#"+strconv.Itoa(n), part)
			part, n = map[int64]int{}, n+1
		}
	}
	if len(part) > 0 {
		r.points(mid+"#"+strconv.Itoa(n), part)
	}
}

func (r *GvgRelay) endLocked(room *gvgRoom, msg map[string]any) {
	room.playing, room.mid = false, ""
	for _, m := range room.all() {
		r.world.Leave(m)
		r.hub.sendIfLive(m, msg)
	}
	r.changedLocked(room)
}

// EngineLost: worldd mất kết nối, các trận đang đấu huỷ (không tính thắng thua).
func (r *GvgRelay) EngineLost() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, room := range r.rooms {
		if room.playing {
			log.Printf("gvg: huỷ trận %s (mất worldd)", room.mid)
			r.endLocked(room, map[string]any{"t": "gvg_over", "win": -1, "score": []int{0, 0}, "reason": "engine_lost"})
		}
	}
}

// Sweep: bỏ lời mời quá hạn.
func (r *GvgRelay) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
}

func (r *GvgRelay) sweepLocked() {
	now := r.now()
	for o, inv := range r.pend {
		if now.Sub(inv.at) >= gvgInviteTTL {
			delete(r.pend, o)
			r.hub.sendIfLive(inv.from, map[string]any{"t": "gvg_answered", "id": o.ID, "name": o.Name, "reason": "timeout"})
			r.hub.sendIfLive(o, map[string]any{"t": "gvg_invite_end"})
		}
	}
	for id, at := range r.asked {
		if now.Sub(at) > gvgInviteTTL {
			delete(r.asked, id)
		}
	}
}

// ---------------------------------------------------------------- tin ra

func (r *GvgRelay) changedLocked(room *gvgRoom) {
	st := r.stateLocked(room)
	for _, m := range room.all() {
		r.hub.sendIfLive(m, st)
	}
	list := r.listLocked()
	for s := range r.watch {
		r.hub.sendIfLive(s, list)
	}
}

func (r *GvgRelay) stateLocked(room *gvgRoom) map[string]any {
	sides := []any{}
	for _, sd := range room.sides {
		if sd == nil {
			sides = append(sides, nil)
			continue
		}
		sides = append(sides, map[string]any{"gid": sd.gid, "name": sd.name, "mark": sd.mark, "master": sd.members[0].ID,
			"members": r.hub.gvgMembers(sd.members)})
	}
	return map[string]any{"t": "gvg_room", "room": map[string]any{"code": room.code, "playing": room.playing,
		"host": room.host.members[0].ID, "max": gvgSideMax, "sides": sides}}
}

func (h *Hub) gvgMembers(in []*Session) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []map[string]any{}
	for _, m := range in {
		look := map[string]string{}
		for k, v := range m.Look {
			look[k] = v
		}
		out = append(out, map[string]any{"id": m.ID, "name": m.Name, "look": look})
	}
	return out
}

func (r *GvgRelay) listLocked() map[string]any {
	out := []map[string]any{}
	for _, room := range r.rooms {
		sides := []any{}
		for _, sd := range room.sides {
			if sd == nil {
				sides = append(sides, nil)
			} else {
				sides = append(sides, map[string]any{"gid": sd.gid, "name": sd.name, "mark": sd.mark, "count": len(sd.members)})
			}
		}
		out = append(out, map[string]any{"code": room.code, "playing": room.playing, "sides": sides})
	}
	return map[string]any{"t": "gvg_list", "rooms": out, "max": gvgSideMax}
}
