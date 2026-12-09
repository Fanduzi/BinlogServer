package replication

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"binlog_server/internal/tasks"

	sqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/google/uuid"
)

const (
	rawDumpReadBufSize    = 2 << 20 // 2 MiB userspace socket read buffer
	rawDumpInitPktBufSize = 64 << 10
	rawDumpMaxPacketLen   = (1 << 24) - 1 // MySQL 3-byte packet payload ceiling (16 MiB - 1)
	semiSyncMaxBatchTxns  = 1024          // upper bound on semi-sync transactions per fdatasync+ACK wave
)

var rawDumpBufReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, rawDumpReadBufSize)
	},
}

func acquireRawDumpReader(r io.Reader) *bufio.Reader {
	br := rawDumpBufReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func releaseRawDumpReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(nil)
	rawDumpBufReaderPool.Put(br)
}

// rawDumpSyncer implements binlogSyncer directly over an authenticated MySQL
// connection from connectSource. Unlike go-mysql's BinlogSyncer, it reads
// MySQL packet frames straight from a 2 MiB bufio.Reader into reusable buffers
// with zero per-event channel hops, zero per-event SetReadDeadline syscalls,
// zero per-event heap allocations, and batched semi-sync group-commit ACKs.
type rawDumpSyncer struct {
	r    *MySQLRunner
	ctx  context.Context
	task tasks.Task
	cfg  replication.BinlogSyncerConfig

	mu         sync.Mutex
	conn       *sqlclient.Conn
	rawConn    net.Conn
	running    bool
	closed     atomic.Bool
	lastConnID atomic.Uint32
}

func newRawDumpSyncer(r *MySQLRunner, ctx context.Context, task tasks.Task, cfg replication.BinlogSyncerConfig) *rawDumpSyncer {
	return &rawDumpSyncer{
		r:    r,
		ctx:  ctx,
		task: task,
		cfg:  cfg,
	}
}

func (s *rawDumpSyncer) LastConnectionID() uint32 {
	return s.lastConnID.Load()
}

func (s *rawDumpSyncer) Close() {
	s.closed.Store(true)
	s.mu.Lock()
	c := s.conn
	rc := s.rawConn
	s.conn = nil
	s.rawConn = nil
	s.running = false
	s.mu.Unlock()
	if rc != nil {
		_ = rc.SetReadDeadline(time.Now().Add(-time.Second))
	}
	if c != nil {
		_ = c.Close()
	}
}

func (s *rawDumpSyncer) StartSync(pos gomysql.Position) (binlogStreamer, error) {
	conn, semiSync, err := s.prepare()
	if err != nil {
		return nil, err
	}
	if err := s.writeBinlogDumpCommand(conn, pos); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return s.finishStart(conn, pos, semiSync), nil
}

func (s *rawDumpSyncer) StartSyncGTID(gset gomysql.GTIDSet) (binlogStreamer, error) {
	conn, semiSync, err := s.prepare()
	if err != nil {
		return nil, err
	}
	var errDump error
	if s.cfg.Flavor == gomysql.MariaDBFlavor {
		errDump = s.writeBinlogDumpMariadbGTIDCommand(conn, gset)
	} else {
		errDump = s.writeBinlogDumpMysqlGTIDCommand(conn, gset)
	}
	if errDump != nil {
		return nil, errors.Join(errDump, conn.Close())
	}
	return s.finishStart(conn, gomysql.Position{Pos: 4}, semiSync), nil
}

func (s *rawDumpSyncer) finishStart(conn *sqlclient.Conn, pos gomysql.Position, semiSync bool) *rawDumpStreamer {
	rawConn := conn.Conn.Conn
	// Clear the handshake I/O deadlines; streaming uses 1/sec idle deadlines
	// and a cancel watcher instead of per-packet SetReadDeadline syscalls.
	_ = rawConn.SetReadDeadline(time.Time{})
	_ = rawConn.SetWriteDeadline(time.Time{})

	s.mu.Lock()
	s.conn = conn
	s.rawConn = rawConn
	s.running = true
	s.mu.Unlock()

	if s.closed.Load() {
		_ = rawConn.SetReadDeadline(time.Now().Add(-time.Second))
		_ = conn.Close()
	}

	return &rawDumpStreamer{
		syncer:         s,
		conn:           conn,
		rawConn:        rawConn,
		br:             acquireRawDumpReader(rawConn),
		pktBuf:         make([]byte, 0, rawDumpInitPktBufSize),
		semiSyncActive: semiSync,
		flavor:         s.cfg.Flavor,
		fillZeroLogPos: s.cfg.FillZeroLogPos,
		nextPos:        pos,
	}
}

func (s *rawDumpSyncer) prepare() (*sqlclient.Conn, bool, error) {
	if s.closed.Load() {
		return nil, false, replication.ErrSyncClosed
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil, false, errors.New("raw dump syncer already running")
	}
	s.mu.Unlock()

	dialCtx := withSourceDialer(s.ctx, s.cfg.Dialer)
	conn, err := connectSource(dialCtx, s.task.Source)
	if err != nil {
		return nil, false, err
	}
	s.lastConnID.Store(conn.GetConnectionID())

	// Match go-mysql's BinlogSyncer.registerSlave + enableSemiSync protocol
	// handshake verbatim so MySQL 5.7/8.0/8.4 and MariaDB 10/11 behave identically.
	if err := s.setupSession(conn); err != nil {
		return nil, false, errors.Join(err, conn.Close())
	}
	semiSync, err := s.enableSemiSync(conn)
	if err != nil {
		return nil, false, errors.Join(err, conn.Close())
	}
	return conn, semiSync, nil
}

func (s *rawDumpSyncer) setupSession(conn *sqlclient.Conn) error {
	if len(s.cfg.Charset) > 0 {
		if err := conn.SetCharset(s.cfg.Charset); err != nil {
			return err
		}
	}
	res, err := conn.Execute("SHOW GLOBAL VARIABLES LIKE 'BINLOG_CHECKSUM'")
	if err != nil {
		return err
	}
	if res != nil && res.Resultset != nil && res.RowNumber() > 0 {
		if val, _ := res.GetString(0, 1); val != "" {
			if _, err := conn.Execute(`SET @master_binlog_checksum='NONE', @source_binlog_checksum='NONE'`); err != nil {
				return err
			}
		}
	}
	if s.cfg.Flavor == gomysql.MariaDBFlavor {
		if _, err := conn.Execute("SET @mariadb_slave_capability=4"); err != nil {
			return fmt.Errorf("failed to set @mariadb_slave_capability=4: %w", err)
		}
	}
	if s.cfg.HeartbeatPeriod > 0 {
		q := fmt.Sprintf("SET @master_heartbeat_period = %d, @source_heartbeat_period = %d",
			s.cfg.HeartbeatPeriod, s.cfg.HeartbeatPeriod)
		if _, err := conn.Execute(q); err != nil {
			return err
		}
	}
	slaveUUID, err := uuid.NewUUID()
	if err != nil {
		return err
	}
	if _, err := conn.Execute(fmt.Sprintf("SET @slave_uuid = '%s', @replica_uuid = '%s'", slaveUUID, slaveUUID)); err != nil {
		return err
	}
	if err := s.writeRegisterSlaveCommand(conn); err != nil {
		return err
	}
	if _, err := conn.ReadOKPacket(); err != nil {
		return err
	}
	return nil
}

func (s *rawDumpSyncer) enableSemiSync(conn *sqlclient.Conn) (bool, error) {
	if !s.cfg.SemiSyncEnabled {
		return false, nil
	}
	res, err := conn.Execute("SHOW VARIABLES WHERE Variable_name IN ('rpl_semi_sync_master_enabled', 'rpl_semi_sync_source_enabled')")
	if err != nil {
		return false, err
	}
	val := ""
	if res != nil && res.Resultset != nil && res.RowNumber() > 0 {
		val, _ = res.GetString(0, 1)
	}
	if !strings.EqualFold(strings.TrimSpace(val), "ON") {
		log.Printf("source does not support semi-sync replication task=%s; continuing async", s.task.ID)
		return false, nil
	}
	if _, err := conn.Execute(`SET @rpl_semi_sync_slave = 1, @rpl_semi_sync_replica = 1;`); err != nil {
		return false, err
	}
	return true, nil
}

func (s *rawDumpSyncer) writeRegisterSlaveCommand(conn *sqlclient.Conn) error {
	conn.ResetSequence()
	hostname := s.cfg.Localhost
	if len(hostname) == 0 {
		hostname, _ = os.Hostname()
	}
	if len(hostname) > 255 {
		hostname = hostname[:255]
	}
	data := make([]byte, 4+1+4+1+len(hostname)+1+len(s.cfg.User)+1+2+4+4)
	pos := 4
	data[pos] = gomysql.COM_REGISTER_SLAVE
	pos++
	binary.LittleEndian.PutUint32(data[pos:], s.cfg.ServerID)
	pos += 4
	data[pos] = uint8(len(hostname))
	pos++
	pos += copy(data[pos:], hostname)
	data[pos] = uint8(len(s.cfg.User))
	pos++
	pos += copy(data[pos:], s.cfg.User)
	data[pos] = 0 // empty password
	pos++
	binary.LittleEndian.PutUint16(data[pos:], s.cfg.Port)
	pos += 2
	binary.LittleEndian.PutUint32(data[pos:], 0) // replication rank
	pos += 4
	binary.LittleEndian.PutUint32(data[pos:], 0) // master ID
	return conn.WritePacket(data)
}

func (s *rawDumpSyncer) writeBinlogDumpCommand(conn *sqlclient.Conn, p gomysql.Position) error {
	conn.ResetSequence()
	data := make([]byte, 4+1+4+2+4+len(p.Name))
	pos := 4
	data[pos] = gomysql.COM_BINLOG_DUMP
	pos++
	binary.LittleEndian.PutUint32(data[pos:], p.Pos)
	pos += 4
	flag := s.cfg.DumpCommandFlag
	if s.cfg.FillZeroLogPos && s.cfg.Flavor == gomysql.MariaDBFlavor {
		flag |= replication.BINLOG_SEND_ANNOTATE_ROWS_EVENT
	}
	binary.LittleEndian.PutUint16(data[pos:], flag)
	pos += 2
	binary.LittleEndian.PutUint32(data[pos:], s.cfg.ServerID)
	pos += 4
	copy(data[pos:], p.Name)
	return conn.WritePacket(data)
}

func (s *rawDumpSyncer) writeBinlogDumpMysqlGTIDCommand(conn *sqlclient.Conn, gset gomysql.GTIDSet) error {
	gtidData := gset.Encode()
	conn.ResetSequence()
	data := make([]byte, 4+1+2+4+4+8+4+len(gtidData))
	pos := 4
	data[pos] = gomysql.COM_BINLOG_DUMP_GTID
	pos++
	binary.LittleEndian.PutUint16(data[pos:], 0) // flags
	pos += 2
	binary.LittleEndian.PutUint32(data[pos:], s.cfg.ServerID)
	pos += 4
	binary.LittleEndian.PutUint32(data[pos:], 0) // empty filename length
	pos += 4
	binary.LittleEndian.PutUint64(data[pos:], 4) // binlog pos 4
	pos += 8
	binary.LittleEndian.PutUint32(data[pos:], uint32(len(gtidData)))
	pos += 4
	copy(data[pos:], gtidData)
	return conn.WritePacket(data)
}

func (s *rawDumpSyncer) writeBinlogDumpMariadbGTIDCommand(conn *sqlclient.Conn, gset gomysql.GTIDSet) error {
	startPos := gset.String()
	if _, err := conn.Execute(fmt.Sprintf("SET @slave_connect_state='%s'", startPos)); err != nil {
		return fmt.Errorf("failed to set @slave_connect_state='%s': %w", startPos, err)
	}
	if _, err := conn.Execute("SET @slave_gtid_strict_mode=1"); err != nil {
		return fmt.Errorf("failed to set @slave_gtid_strict_mode=1: %w", err)
	}
	return s.writeBinlogDumpCommand(conn, gomysql.Position{Name: "", Pos: 0})
}

// rawDumpStreamer reads MySQL binlog dump packets directly from rawConn via a
// 2 MiB bufio.Reader and drives the runLoop without intermediate channels.
type rawDumpStreamer struct {
	syncer         *rawDumpSyncer
	conn           *sqlclient.Conn
	rawConn        net.Conn
	br             *bufio.Reader
	pktBuf         []byte
	semiSyncActive bool
	flavor         string
	fillZeroLogPos bool
	crc32          bool
	nextPos        gomysql.Position

	// Pre-allocated event containers reused across all packets in pumpRaw.
	pktHdr  [4]byte
	hdr     replication.EventHeader
	generic replication.GenericEvent
	ev      replication.BinlogEvent
	ackBuf  [160]byte
}

// GetEvent implements binlogStreamer for compatibility; production runs use
// pumpRaw directly on the streaming goroutine for zero-copy, zero-channel speed.
func (s *rawDumpStreamer) GetEvent(ctx context.Context) (*replication.BinlogEvent, error) {
	if dl, ok := ctx.Deadline(); ok {
		if err := s.rawConn.SetReadDeadline(dl); err != nil {
			return nil, err
		}
	}
	for {
		ev, _, eof, err := s.readNextEvent()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return nil, context.DeadlineExceeded
			}
			return nil, err
		}
		if eof || ev == nil {
			continue
		}
		// Copy out when called through GetEvent because caller may retain ev.
		hdrCopy := *ev.Header
		rawCopy := append([]byte(nil), ev.RawData...)
		out := &replication.BinlogEvent{Header: &hdrCopy, RawData: rawCopy, Event: ev.Event}
		if g, ok := ev.Event.(*replication.GenericEvent); ok {
			out.Event = &replication.GenericEvent{Data: append([]byte(nil), g.Data...)}
		}
		return out, nil
	}
}

func (s *rawDumpStreamer) abort() {
	if s.rawConn != nil {
		_ = s.rawConn.SetReadDeadline(time.Now().Add(-time.Second))
	}
}

// readPacketInto reads one logical MySQL packet (including >16 MiB multi-packet
// continuations) directly into s.pktBuf. On the read direction we accept both
// MySQL 8.0 continuous Ack_receiver sequence numbers and MySQL 5.6 reset-to-1
// sequence numbers, while strictly checking seq+1 on multi-packet continuations.
func (s *rawDumpStreamer) readPacketInto() ([]byte, error) {
	// Zero-copy fast path: when the entire packet sits inside the 2 MiB
	// bufio.Reader buffer, return a slice directly into the buffer and advance
	// the read pointer without copying into s.pktBuf. Safe because pumpRaw
	// consumes ev.RawData synchronously before the next readPacketInto call.
	if s.br.Buffered() >= 4 {
		hdr, err := s.br.Peek(4)
		if err == nil {
			pktLen := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
			if pktLen < rawDumpMaxPacketLen && 4+pktLen <= s.br.Buffered() {
				frame, err := s.br.Peek(4 + pktLen)
				if err == nil {
					if _, discardErr := s.br.Discard(4 + pktLen); discardErr == nil {
						return frame[4:], nil
					}
				}
			}
		}
	}

	if _, err := io.ReadFull(s.br, s.pktHdr[:]); err != nil {
		return nil, err
	}
	pktLen := int(s.pktHdr[0]) | int(s.pktHdr[1])<<8 | int(s.pktHdr[2])<<16
	seq := s.pktHdr[3]
	if pktLen == 0 {
		return s.pktBuf[:0], nil
	}
	if cap(s.pktBuf) < pktLen {
		s.pktBuf = make([]byte, pktLen)
	} else {
		s.pktBuf = s.pktBuf[:pktLen]
	}
	if _, err := io.ReadFull(s.br, s.pktBuf); err != nil {
		return nil, err
	}
	for pktLen == rawDumpMaxPacketLen {
		if _, err := io.ReadFull(s.br, s.pktHdr[:]); err != nil {
			return nil, err
		}
		if s.pktHdr[3] != seq+1 {
			return nil, fmt.Errorf("invalid continuation sequence %d != %d", s.pktHdr[3], seq+1)
		}
		seq = s.pktHdr[3]
		pktLen = int(s.pktHdr[0]) | int(s.pktHdr[1])<<8 | int(s.pktHdr[2])<<16
		if pktLen == 0 {
			break
		}
		cur := len(s.pktBuf)
		need := cur + pktLen
		if cap(s.pktBuf) < need {
			grown := make([]byte, need, max(need, cap(s.pktBuf)*2))
			copy(grown, s.pktBuf)
			s.pktBuf = grown
		} else {
			s.pktBuf = s.pktBuf[:need]
		}
		if _, err := io.ReadFull(s.br, s.pktBuf[cur:need]); err != nil {
			return nil, err
		}
	}
	return s.pktBuf, nil
}

func (s *rawDumpStreamer) readNextEvent() (ev *replication.BinlogEvent, needACK bool, eof bool, err error) {
	pkt, err := s.readPacketInto()
	if err != nil {
		return nil, false, false, err
	}
	if len(pkt) == 0 {
		return nil, false, true, nil
	}
	switch pkt[0] {
	case gomysql.OK_HEADER:
	case gomysql.ERR_HEADER:
		return nil, false, false, s.conn.HandleErrorPacket(pkt)
	case gomysql.EOF_HEADER:
		return nil, false, true, nil
	default:
		return nil, false, true, nil
	}

	payload := pkt[1:]
	if s.semiSyncActive && len(payload) >= 2 && payload[0] == replication.SemiSyncIndicator {
		needACK = payload[1] == 0x01
		payload = payload[2:]
	}
	if len(payload) < replication.EventHeaderSize {
		return nil, false, false, fmt.Errorf("binlog event truncated: %d bytes", len(payload))
	}

	h := &s.hdr
	h.Timestamp = binary.LittleEndian.Uint32(payload[0:4])
	h.EventType = replication.EventType(payload[4])
	h.ServerID = binary.LittleEndian.Uint32(payload[5:9])
	h.EventSize = binary.LittleEndian.Uint32(payload[9:13])
	h.LogPos = binary.LittleEndian.Uint32(payload[13:17])
	h.Flags = binary.LittleEndian.Uint16(payload[17:19])

	if h.LogPos > 0 {
		s.nextPos.Pos = h.LogPos
	} else if s.fillZeroLogPos && s.flavor == gomysql.MariaDBFlavor && (h.Flags&replication.LOG_EVENT_ARTIFICIAL_F) == 0 {
		calculated := s.nextPos.Pos + h.EventSize
		h.LogPos = calculated
		s.nextPos.Pos = calculated
	}

	body := payload[replication.EventHeaderSize:]
	s.ev.Header = h
	s.ev.RawData = payload

	switch h.EventType {
	case replication.FORMAT_DESCRIPTION_EVENT:
		fde := &replication.FormatDescriptionEvent{}
		if err := fde.Decode(body); err != nil {
			return nil, false, false, err
		}
		s.crc32 = fde.ChecksumAlgorithm == replication.BINLOG_CHECKSUM_ALG_CRC32
		s.ev.Event = fde
	case replication.ROTATE_EVENT:
		if s.crc32 && len(body) >= replication.BinlogChecksumLength {
			body = body[:len(body)-replication.BinlogChecksumLength]
		}
		rot := &replication.RotateEvent{}
		if err := rot.Decode(body); err != nil {
			return nil, false, false, err
		}
		s.nextPos.Name = string(rot.NextLogName)
		s.nextPos.Pos = uint32(rot.Position)
		s.ev.Event = rot
	default:
		if s.crc32 && len(body) >= replication.BinlogChecksumLength {
			body = body[:len(body)-replication.BinlogChecksumLength]
		}
		s.generic.Data = body
		s.ev.Event = &s.generic
	}
	return &s.ev, needACK, false, nil
}

// replySemiSyncACK sends one MySQL semi-sync ACK packet with sequence number 0
// covering all transactions up to and including pos.
func (s *rawDumpStreamer) replySemiSyncACK(pos gomysql.Position) error {
	payloadLen := 1 + 8 + len(pos.Name)
	total := 4 + payloadLen
	var buf []byte
	if total <= len(s.ackBuf) {
		buf = s.ackBuf[:total]
	} else {
		buf = make([]byte, total)
	}
	buf[0] = byte(payloadLen)
	buf[1] = byte(payloadLen >> 8)
	buf[2] = byte(payloadLen >> 16)
	buf[3] = 0x00 // Ack_receiver reads every client ACK packet with seq = 0.
	buf[4] = replication.SemiSyncIndicator
	binary.LittleEndian.PutUint64(buf[5:13], uint64(pos.Pos))
	copy(buf[13:], pos.Name)
	_, err := s.rawConn.Write(buf)
	return err
}

// waitNextByte waits for at least 1 byte to arrive in s.br without advancing
// the read cursor, so a short group-commit or idle-poll read deadline can never
// expire mid-packet and corrupt MySQL packet framing. Once a byte arrives, the
// short deadline is replaced with readTimeout before reading the full packet.
func (s *rawDumpStreamer) waitNextByte(wait, readTimeout time.Duration) error {
	if s.br.Buffered() > 0 {
		return nil
	}
	if wait > 0 {
		if err := s.rawConn.SetReadDeadline(time.Now().Add(wait)); err != nil {
			return err
		}
	}
	_, err := s.br.Peek(1)
	if err != nil {
		return err
	}
	if readTimeout > 0 {
		return s.rawConn.SetReadDeadline(time.Now().Add(readTimeout))
	}
	return s.rawConn.SetReadDeadline(time.Time{})
}
