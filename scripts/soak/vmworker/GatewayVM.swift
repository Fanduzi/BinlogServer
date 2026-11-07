// input: Virtualization.framework vsock connections, owned loopback TCP.
// output: host-role BSVS0001 relay, DONE/PROTOCOL_ERROR/STREAM_ABORT status.
// pos: host gateway VM for framed vsock <-> TCP bridging.
// note: endpoint aborts carry an endpoint: prefix; protocol wins always.
import Foundation
import Virtualization

func status(_ message: String) {
    fputs(message + "\n", stderr)
    fflush(stderr)
}

// Set when this launcher (not the guest) initiated shutdown: deadline or
// signal. The delegate then exits with this code instead of 0/1 so a
// host-initiated stop is not masked by guestDidStop.
var hostInitiatedExitCode: Int32?
var terminating = false

final class GatewayDelegate: NSObject, VZVirtualMachineDelegate {
    func guestDidStop(_ virtualMachine: VZVirtualMachine) {
        status("SOAK_VM_HOST_GUEST_STOPPED")
        exit(hostInitiatedExitCode ?? 0)
    }

    func virtualMachine(_ virtualMachine: VZVirtualMachine, didStopWithError error: Error) {
        status("SOAK_VM_HOST_ERROR: \(error)")
        exit(hostInitiatedExitCode ?? 1)
    }
}

struct RouteConfig {
    var outbound: [UInt32: UInt16]  // guest vsock port -> host loopback TCP port
    var inbound: [UInt16: UInt32]   // host loopback TCP listen port -> guest vsock port
    var timeoutSeconds: Int
    var maxConnections: Int
}

func configError(_ message: String) -> Never {
    status("SOAK_VM_HOST_INVALID: \(message)")
    exit(1)
}

func parsePortKey(_ key: String, _ label: String) -> UInt32 {
    guard !key.isEmpty, key.allSatisfy({ $0 >= "0" && $0 <= "9" }),
          let value = UInt32(key), value >= 1, value <= 65535 else {
        configError("\(label) port key out of range: \(key)")
    }
    return value
}

func jsonBoundedInt(_ value: Any, _ label: String, _ low: Int, _ high: Int) -> Int {
    guard let number = value as? NSNumber,
          CFGetTypeID(number) != CFBooleanGetTypeID() else {
        configError("\(label) is not an integer in \(low)..\(high)")
    }
    // Integral floats such as 1.0 are not integers for this schema.
    let objCType = String(cString: number.objCType)
    guard objCType != "f", objCType != "d" else {
        configError("\(label) is not an integer in \(low)..\(high)")
    }
    guard number.intValue >= low, number.intValue <= high else {
        configError("\(label) is not an integer in \(low)..\(high)")
    }
    return number.intValue
}

func parseRoutes(_ raw: String) -> RouteConfig {
    let object: Any
    do {
        object = try JSONSerialization.jsonObject(with: Data(raw.utf8))
    } catch {
        configError("routes config is not valid JSON")
    }
    guard let dict = object as? [String: Any] else {
        configError("routes config is not an object")
    }
    let allowed: Set<String> = ["outbound", "inbound", "timeout_seconds", "max_connections"]
    guard Set(dict.keys).isSubset(of: allowed) else {
        configError("routes config contains unknown fields")
    }
    guard let outboundRaw = dict["outbound"] as? [String: Any],
          let inboundRaw = dict["inbound"] as? [String: Any],
          dict["timeout_seconds"] != nil,
          dict["max_connections"] != nil else {
        configError("routes config is missing required fields")
    }
    var config = RouteConfig(
        outbound: [:], inbound: [:],
        timeoutSeconds: jsonBoundedInt(dict["timeout_seconds"]!, "timeout_seconds", 1, 1800),
        maxConnections: jsonBoundedInt(dict["max_connections"]!, "max_connections", 1, 64))
    for (key, value) in outboundRaw {
        config.outbound[parsePortKey(key, "outbound")] = UInt16(jsonBoundedInt(value, "outbound target", 1, 65535))
    }
    for (key, value) in inboundRaw {
        config.inbound[UInt16(parsePortKey(key, "inbound"))] = UInt32(jsonBoundedInt(value, "inbound target", 1, 65535))
    }
    return config
}

func requireRegularFile(_ path: String, _ label: String) -> URL {
    let url = URL(fileURLWithPath: path).resolvingSymlinksInPath().standardizedFileURL
    let attrs: [FileAttributeKey: Any]
    do {
        attrs = try FileManager.default.attributesOfItem(atPath: url.path)
    } catch {
        configError("\(label) not readable: \(error)")
    }
    guard attrs[.type] as? FileAttributeType == .typeRegular else {
        configError("\(label) is not a regular file")
    }
    return url
}

func loadRoutesFile(_ path: String) -> String {
    let url = requireRegularFile(path, "ROUTES_JSON_PATH")
    guard let attrs = try? FileManager.default.attributesOfItem(atPath: url.path),
          let size = (attrs[.size] as? NSNumber)?.int64Value, size <= 16 * 1024 else {
        configError("routes config exceeds 16KiB")
    }
    let data: Data
    do {
        data = try Data(contentsOf: url)
    } catch {
        configError("ROUTES_JSON_PATH not readable: \(error)")
    }
    guard data.count <= 16 * 1024, let raw = String(data: data, encoding: .utf8) else {
        configError("routes config is oversized or not UTF-8")
    }
    return raw
}

func requireImage(_ path: String, _ label: String, minBytes: Int64, maxBytes: Int64) -> URL {
    let url = requireRegularFile(path, label)
    let attrs = try! FileManager.default.attributesOfItem(atPath: url.path)
    guard let size = (attrs[.size] as? NSNumber)?.int64Value,
          size >= minBytes, size <= maxBytes, size % 512 == 0 else {
        configError("\(label) size not in \(minBytes)..\(maxBytes) multiple of 512")
    }
    return url
}

func deviceInode(_ url: URL) -> (UInt64, UInt64) {
    let attrs = (try? FileManager.default.attributesOfItem(atPath: url.path)) ?? [:]
    let dev = (attrs[.systemNumber] as? NSNumber)?.uint64Value ?? 0
    let ino = (attrs[.systemFileNumber] as? NSNumber)?.uint64Value ?? 0
    return (dev, ino)
}

func loopbackAddress(port: UInt16) -> sockaddr_in {
    var address = sockaddr_in()
    address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
    address.sin_family = sa_family_t(AF_INET)
    address.sin_port = port.bigEndian
    inet_pton(AF_INET, "127.0.0.1", &address.sin_addr)
    return address
}

// lastListenErrno records the precise POSIX errno from the most recent
// loopbackListener failure (setsockopt/bind/listen) so callers can
// discriminate real causes instead of a generic bind message.
var lastListenErrno: Int32 = 0

func loopbackListener(port: UInt16) -> Int32? {
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { return nil }
    // SO_REUSEADDR allows rebinding a port still held in TIME_WAIT by a
    // previously closed listener; it does NOT permit a second live bind
    // (no SO_REUSEPORT) and keeps the owned-PID exclusivity guard.
    var reuse: Int32 = 1
    if setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &reuse,
                  socklen_t(MemoryLayout<Int32>.size)) != 0 {
        lastListenErrno = errno
        close(fd)
        return nil
    }
    var address = loopbackAddress(port: port)
    let bound = withUnsafePointer(to: &address) { ptr in
        ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
            bind(fd, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
        }
    }
    guard bound == 0, listen(fd, 64) == 0 else {
        lastListenErrno = errno
        close(fd)
        return nil
    }
    _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK)
    _ = fcntl(fd, F_SETFD, fcntl(fd, F_GETFD) | FD_CLOEXEC)
    return fd
}

// connectLoopbackBounded performs a nonblocking connect to 127.0.0.1 and
// waits for completion with poll in slices up to a 5s monotonic deadline.
func connectLoopbackBounded(port: UInt16) -> Int32? {
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { return nil }
    _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK)
    var address = loopbackAddress(port: port)
    let connected = withUnsafePointer(to: &address) { ptr in
        ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
            connect(fd, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
        }
    }
    if connected != 0 && errno != EINPROGRESS {
        close(fd)
        return nil
    }
    if connected != 0 {
        let deadline = DispatchTime.now().uptimeNanoseconds + 5_000_000_000
        while true {
            let remaining = Int64(deadline) - Int64(DispatchTime.now().uptimeNanoseconds)
            guard remaining > 0 else {
                close(fd)
                return nil
            }
            let sliceMs = min((remaining + 999_999) / 1_000_000, Int64(250))
            var pfd = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
            let n = poll(&pfd, 1, Int32(sliceMs))
            if n < 0 {
                if errno == EINTR { continue }
                close(fd)
                return nil
            }
            if n == 0 { continue }
            var socketError: Int32 = 0
            var length = socklen_t(MemoryLayout<Int32>.size)
            guard getsockopt(fd, SOL_SOCKET, SO_ERROR, &socketError, &length) == 0,
                  socketError == 0 else {
                close(fd)
                return nil
            }
            break
        }
    }
    _ = fcntl(fd, F_SETFD, fcntl(fd, F_GETFD) | FD_CLOEXEC)
    return fd
}

func setBlocking(_ fd: Int32) {
    _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) & ~O_NONBLOCK)
}

func writeAll(_ fd: Int32, _ buffer: UnsafePointer<UInt8>, _ count: Int) -> Bool {
    var written = 0
    while written < count {
        let n = write(fd, buffer + written, count - written)
        if n < 0 {
            if errno == EINTR { continue }
            return false
        }
        if n == 0 { return false }
        written += n
    }
    return true
}

// One stream pair owning an optional loopback TCP fd and an optional VZ
// vsock connection. It is registered at accept time, before either endpoint
// exists, so pending endpoints count against capacity and teardown sees
// them. Endpoints install under the pair lock: installing into a torn-down
// pair closes the new endpoint without storing it. Pumps start exactly once
// when both endpoints exist and capture immutable fd values. Teardown
// before pumps closes endpoints immediately; teardown during pumps only
// SHUT_RDWRs to unblock them — the fds themselves are closed after both
// directions have returned, so a blocked pump can never read a reused fd.
// The VZ connection object is always closed on the main queue.
final class StreamPair {
    private enum State { case pending, running, closing, done }

    private var state: State = .pending
    private var tcpFd: Int32 = -1
    private var vsock: VZVirtioSocketConnection?
    private var finishedFired = false
    private let lock = NSLock()
    var onFinished: ((StreamPair) -> Void)?

    // Must be called with lock held. Returns the immutable fds for both
    // pumps exactly once, when the pair transitions pending -> running.
    private func beginIfReadyLocked() -> (tcp: Int32, vsockFd: Int32)? {
        guard state == .pending, tcpFd >= 0, vsock != nil else { return nil }
        state = .running
        return (tcpFd, Int32(vsock!.fileDescriptor))
    }

    func installTCP(_ fd: Int32) {
        lock.lock()
        guard state != .closing, state != .done else {
            lock.unlock()
            close(fd)
            return
        }
        tcpFd = fd
        let fds = beginIfReadyLocked()
        lock.unlock()
        if let fds {
            startFramed(tcp: fds.tcp, vsockFd: fds.vsockFd)
        }
    }

    func installVsock(_ connection: VZVirtioSocketConnection) {
        lock.lock()
        guard state != .closing, state != .done else {
            lock.unlock()
            DispatchQueue.main.async { connection.close() }
            return
        }
        vsock = connection
        let fds = beginIfReadyLocked()
        lock.unlock()
        if let fds {
            startFramed(tcp: fds.tcp, vsockFd: fds.vsockFd)
        }
    }

    // Host-role BSVS0001 framed relay: borrows immutable TCP/vsock fds,
    // joins both worker directions before returning, then the pair's single
    // final close proceeds. Physical vsock half-close is never used; only
    // the TCP side is half-closed (SHUT_WR) on remote FIN.
    private func startFramed(tcp: Int32, vsockFd: Int32) {
        setBlocking(tcp)
        setBlocking(vsockFd)
        DispatchQueue.global().async {
            var protocolFailure: String?
            let bodyReason = self.hostFramedRelay(tcp: tcp, vsockFd: vsockFd,
                                                  protocolFailure: &protocolFailure)
            // A late control-write failure recorded by a joined worker
            // beats both an endpoint reason and a nil body result.
            if let reason = protocolFailure ?? bodyReason {
                if reason.hasPrefix("endpoint:") {
                    status("SOAK_BRIDGE_STREAM_ABORT role=host \(reason)")
                } else {
                    status("SOAK_BRIDGE_PROTOCOL_ERROR \(reason)")
                }
            } else {
                status("SOAK_BRIDGE_PROTOCOL_DONE role=host")
            }
            self.finishOnce()
        }
    }

    private func hostFramedRelay(tcp: Int32, vsockFd: Int32, protocolFailure: inout String?) -> String? {
        let group = DispatchGroup()
        let abortSig = DispatchSemaphore(value: 0)
        let stateLock = NSLock()
        var closing = false
        var failure: String?
        let setFail: (String) -> Void = { reason in
            stateLock.lock()
            if failure == nil { failure = reason }
            stateLock.unlock()
        }
        let getFail: () -> String? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            return failure
        }
        let isClosing: () -> Bool = {
            stateLock.lock()
            defer { stateLock.unlock() }
            return closing
        }
        // Cleanup is installed before any worker starts: mark closing so a
        // close-woken TCP reader cannot spawn a fresh endpoint abort, then
        // unblock every worker with SHUT_RDWR and join all started workers;
        // StreamPair closes the borrowed fds only after this returns. Any
        // late worker-recorded failure is published after the join.
        defer {
            stateLock.lock()
            closing = true
            stateLock.unlock()
            shutdown(tcp, SHUT_RDWR)
            shutdown(vsockFd, SHUT_RDWR)
            abortSig.signal()
            group.wait()
            protocolFailure = getFail()
        }

        // Preface: write ours concurrently with reading theirs so an
        // unbuffered duplex transport cannot deadlock. A write error
        // cancels both endpoints so the reader unblocks.
        let preface = Array("BSVS0001".utf8)
        var prefaceOK = false
        group.enter()
        DispatchQueue.global().async {
            prefaceOK = preface.withUnsafeBytes { ptr in
                writeAll(vsockFd, ptr.baseAddress!.assumingMemoryBound(to: UInt8.self), preface.count)
            }
            if !prefaceOK {
                shutdown(tcp, SHUT_RDWR)
                shutdown(vsockFd, SHUT_RDWR)
            }
            group.leave()
        }
        var theirs = [UInt8](repeating: 0, count: preface.count)
        guard readAll(vsockFd, &theirs), theirs == preface else {
            return "bad preface"
        }
        group.wait()
        guard prefaceOK else { return "preface write failed" }

        let sendLock = NSLock()
        let sendFrame: (UInt8, [UInt8]) -> Bool = { typ, payload in
            var frame = [typ,
                         UInt8((payload.count >> 24) & 0xff), UInt8((payload.count >> 16) & 0xff),
                         UInt8((payload.count >> 8) & 0xff), UInt8(payload.count & 0xff)]
            frame.append(contentsOf: payload)
            sendLock.lock()
            defer { sendLock.unlock() }
            return frame.withUnsafeBytes { ptr in
                writeAll(vsockFd, ptr.baseAddress!.assumingMemoryBound(to: UInt8.self), frame.count)
            }
        }

        var localFin = false, localAck = false, remoteFin = false, remoteAck = false
        var closeAckSent = false

        // Local TCP-endpoint abort state, kept separate from the protocol
        // failure flag: ABORT is delivered on a joined writer under
        // sendLock, the raw read loop stays alive so the peer can read it,
        // and a bounded 2s timer (inside the joined group) closes both
        // fds if the peer never finishes. Protocol failures keep priority.
        var endAbort: String?
        var abortOnce = false
        let beginEndpointAbort: (String) -> Void = { reason in
            stateLock.lock()
            if failure == nil && !closing && !abortOnce {
                abortOnce = true
                endAbort = "endpoint: " + reason
                stateLock.unlock()
                group.enter()
                DispatchQueue.global().async {
                    // A failed ABORT control write is a protocol failure,
                    // not another endpoint event: record it and unblock
                    // the reader so the failure cannot be hidden.
                    if !sendFrame(6, []) {
                        setFail("ABORT write failed")
                        shutdown(vsockFd, SHUT_RDWR)
                    }
                    group.leave()
                }
                group.enter()
                DispatchQueue.global().async {
                    if abortSig.wait(timeout: .now() + 2.0) == .timedOut {
                        shutdown(tcp, SHUT_RDWR)
                        shutdown(vsockFd, SHUT_RDWR)
                    }
                    group.leave()
                }
                return
            }
            stateLock.unlock()
        }
        let getEndAbort: () -> String? = {
            stateLock.lock()
            defer { stateLock.unlock() }
            return endAbort
        }

        // dirA: TCP read side -> DATA frames; TCP EOF -> FIN.
        var dirAError: String?
        group.enter()
        DispatchQueue.global().async {
            var buffer = [UInt8](repeating: 0, count: 65536)
            while true {
                let n = read(tcp, &buffer, buffer.count)
                if isClosing() { break }
                if n > 0 {
                    if !sendFrame(1, Array(buffer[0..<n])) {
                        dirAError = "frame write failed"
                        setFail(dirAError!)
                        shutdown(vsockFd, SHUT_RDWR)
                        break
                    }
                    continue
                }
                if n == 0 {
                    stateLock.lock()
                    localFin = true
                    stateLock.unlock()
                    if !sendFrame(2, []) {
                        dirAError = "FIN write failed"
                        setFail(dirAError!)
                        shutdown(vsockFd, SHUT_RDWR)
                    }
                    break
                }
                if errno == EINTR { continue }
                beginEndpointAbort("tcp read \(errno)")
                break
            }
            group.leave()
        }

        while true {
            if let f = getFail() { return f }
            switch readFramed(vsockFd) {
            case .physicalEOF:
                if let f = getFail() { return f }
                if let ea = getEndAbort() { return ea }
                stateLock.lock()
                let ok = closeAckSent
                stateLock.unlock()
                if ok {
                    group.wait()
                    if let e = dirAError { return e }
                    return nil
                }
                return "unexpected physical EOF"
            case .failure(let m):
                if let f = getFail() { return f }
                return m
            case .ok(let typ, let payload):
                stateLock.lock()
                if closeAckSent {
                    // After host CLOSE_ACK only physical EOF is legal;
                    // any frame, including a repeated CLOSE, is a violation.
                    stateLock.unlock()
                    return "frame after CLOSE_ACK"
                }
                stateLock.unlock()
                if typ == 6 {
                    return "endpoint: peer aborted"
                }
                if getEndAbort() != nil {
                    // Local endpoint is dead: consume and discard
                    // in-flight valid frames until the peer closes.
                    continue
                }
                switch typ {
                case 1:
                    stateLock.lock()
                    let bad = remoteFin
                    stateLock.unlock()
                    if bad { return "DATA after FIN" }
                    let written = payload.withUnsafeBytes { ptr in
                        writeAll(tcp, ptr.baseAddress!.assumingMemoryBound(to: UInt8.self), payload.count)
                    }
                    if !written {
                        beginEndpointAbort("tcp write")
                        continue
                    }
                case 2:
                    stateLock.lock()
                    if remoteFin {
                        stateLock.unlock()
                        return "duplicate FIN"
                    }
                    remoteFin = true
                    stateLock.unlock()
                    if shutdown(tcp, SHUT_WR) != 0 {
                        let e = errno
                        beginEndpointAbort("tcp shutdown \(e)")
                        continue
                    }
                    stateLock.lock()
                    remoteAck = true
                    stateLock.unlock()
                    if !sendFrame(3, []) {
                        setFail("ACK write")
                        shutdown(vsockFd, SHUT_RDWR)
                        return "ACK write"
                    }
                case 3:
                    stateLock.lock()
                    if !localFin || localAck {
                        stateLock.unlock()
                        return "unsolicited or duplicate ACK"
                    }
                    localAck = true
                    stateLock.unlock()
                case 4:
                    stateLock.lock()
                    let ok4 = localFin && localAck && remoteFin && remoteAck
                    if !ok4 {
                        stateLock.unlock()
                        return "CLOSE before all FIN/ACK conditions"
                    }
                    closeAckSent = true
                    stateLock.unlock()
                    if !sendFrame(5, []) {
                        setFail("CLOSE_ACK write")
                        shutdown(vsockFd, SHUT_RDWR)
                        return "CLOSE_ACK write"
                    }
                case 5:
                    return "CLOSE_ACK on host role"
                default:
                    return "unknown frame type"
                }
            }
        }
    }

    enum FrameRead {
        case ok(UInt8, [UInt8])
        case physicalEOF
        case failure(String)
    }

    private func readAll(_ fd: Int32, _ buffer: inout [UInt8]) -> Bool {
        var got = 0
        let count = buffer.count
        while got < count {
            let n = buffer.withUnsafeMutableBytes { ptr in
                read(fd, ptr.baseAddress!.advanced(by: got), count - got)
            }
            if n == 0 { return false }
            if n < 0 {
                if errno == EINTR { continue }
                return false
            }
            got += n
        }
        return true
    }

    private func readFramed(_ fd: Int32) -> FrameRead {
        var first = [UInt8](repeating: 0, count: 1)
        while true {
            let n = first.withUnsafeMutableBytes { read(fd, $0.baseAddress!, 1) }
            if n == 0 { return .physicalEOF }
            if n < 0 {
                if errno == EINTR { continue }
                return .failure("read \(errno)")
            }
            break
        }
        var rest = [UInt8](repeating: 0, count: 4)
        guard readAll(fd, &rest) else { return .failure("truncated header") }
        let typ = first[0]
        let length = Int(rest[0]) << 24 | Int(rest[1]) << 16 | Int(rest[2]) << 8 | Int(rest[3])
        switch typ {
        case 1:
            guard length >= 1, length <= 65536 else { return .failure("illegal DATA length") }
            var payload = [UInt8](repeating: 0, count: length)
            guard readAll(fd, &payload) else { return .failure("truncated DATA") }
            return .ok(typ, payload)
        case 2, 3, 4, 5, 6:
            guard length == 0 else { return .failure("control with payload") }
            return .ok(typ, [])
        default:
            return .failure("unknown frame type")
        }
    }

    func teardown() {
        lock.lock()
        switch state {
        case .pending:
            state = .done
            let t = tcpFd
            tcpFd = -1
            let conn = vsock
            vsock = nil
            lock.unlock()
            if t >= 0 { close(t) }
            if let conn { DispatchQueue.main.async { conn.close() } }
            finishOnce()
        case .running:
            state = .closing
            let t = tcpFd
            let v = vsock.map { Int32($0.fileDescriptor) } ?? -1
            // Keep the lock held through both shutdowns: finishOnce cannot
            // run and close these fds until the lock is released, so a
            // blocked pump's numeric fd can never be closed/reused under it.
            // Pumps never take this lock while blocked in read/write.
            if t >= 0 { shutdown(t, SHUT_RDWR) }
            if v >= 0 { shutdown(v, SHUT_RDWR) }
            lock.unlock()
        case .closing, .done:
            lock.unlock()
        }
    }

    private func finishOnce() {
        lock.lock()
        guard !finishedFired else {
            lock.unlock()
            return
        }
        finishedFired = true
        state = .done
        let t = tcpFd
        tcpFd = -1
        let conn = vsock
        vsock = nil
        lock.unlock()
        status("SOAK_BRIDGE_RELAY reason=pair_finished")
        if t >= 0 { close(t) }
        if let conn { DispatchQueue.main.async { conn.close() } }
        onFinished?(self)
    }
}

final class Bridge: NSObject, VZVirtioSocketListenerDelegate {
    let config: RouteConfig
    var socketDevice: VZVirtioSocketDevice?
    let vsockListener = VZVirtioSocketListener()
    var tcpSources: [DispatchSourceRead] = []
    var pairs: [ObjectIdentifier: StreamPair] = [:]
    var closed = false
    let lock = NSLock()

    init(config: RouteConfig) {
        self.config = config
    }

    // Atomic capacity check + registration: pairs.count is the live total,
    // including accepted pairs still awaiting their second endpoint.
    func register(_ pair: StreamPair) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        guard !closed, pairs.count < config.maxConnections else { return false }
        pair.onFinished = { [weak self] finished in
            self?.unregister(finished)
        }
        pairs[ObjectIdentifier(pair)] = pair
        return true
    }

    func unregister(_ pair: StreamPair) {
        lock.lock()
        pairs.removeValue(forKey: ObjectIdentifier(pair))
        lock.unlock()
    }

    // VZVirtioSocketListenerDelegate: guest connected to a registered vsock
    // port. Retain the connection in a pair immediately; the loopback dial
    // runs off this queue.
    func listener(_ listener: VZVirtioSocketListener,
                  shouldAcceptNewConnection connection: VZVirtioSocketConnection,
                  from socketDevice: VZVirtioSocketDevice) -> Bool {
        let port = connection.destinationPort
        guard let tcpPort = config.outbound[port] else {
            status("SOAK_VM_HOST_STREAM_REJECT: no route for vsock port \(port)")
            return false
        }
        let pair = StreamPair()
        guard register(pair) else {
            status("SOAK_VM_HOST_STREAM_REJECT: max_connections reached")
            return false
        }
        pair.installVsock(connection)
        DispatchQueue.global().async {
            guard let tcpFd = connectLoopbackBounded(port: tcpPort) else {
                status("SOAK_VM_HOST_STREAM_ERROR: connect 127.0.0.1:\(tcpPort) failed")
                pair.teardown()
                return
            }
            pair.installTCP(tcpFd)
        }
        return true
    }

    // VZ device operation — main queue only.
    func attach(_ socketDevice: VZVirtioSocketDevice) {
        dispatchPrecondition(condition: .onQueue(.main))
        self.socketDevice = socketDevice
        vsockListener.delegate = self
        for port in config.outbound.keys.sorted() {
            socketDevice.setSocketListener(vsockListener, forPort: port)
        }
    }

    func startInbound(on socketDevice: VZVirtioSocketDevice) -> Bool {
        dispatchPrecondition(condition: .onQueue(.main))
        for (listenPort, guestPort) in config.inbound.sorted(by: { $0.key < $1.key }) {
            guard let listenFd = loopbackListener(port: listenPort) else {
                status("SOAK_VM_HOST_BRIDGE_ERROR: bind 127.0.0.1:\(listenPort) failed errno=\(lastListenErrno)")
                return false
            }
            let source = DispatchSource.makeReadSource(fileDescriptor: listenFd, queue: .global())
            source.setEventHandler { [weak self] in
                self?.acceptInbound(listenFd: listenFd, guestPort: guestPort, device: socketDevice)
            }
            source.setCancelHandler {
                close(listenFd)
            }
            tcpSources.append(source)
        }
        return true
    }

    func resumeInbound() {
        for source in tcpSources {
            source.resume()
        }
    }

    // Raw socket accept loop — runs off main on the source's global queue.
    // The pair is registered and owns clientFd before the VZ connect is
    // dispatched to main.
    func acceptInbound(listenFd: Int32, guestPort: UInt32, device: VZVirtioSocketDevice) {
        while true {
            var address = sockaddr()
            var length = socklen_t(MemoryLayout<sockaddr>.size)
            let clientFd = accept(listenFd, &address, &length)
            if clientFd < 0 {
                if errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR { return }
                status("SOAK_VM_HOST_STREAM_ERROR: accept \(errno)")
                return
            }
            _ = fcntl(clientFd, F_SETFD, fcntl(clientFd, F_GETFD) | FD_CLOEXEC)
            let pair = StreamPair()
            guard register(pair) else {
                status("SOAK_VM_HOST_STREAM_REJECT: max_connections reached")
                close(clientFd)
                continue
            }
            pair.installTCP(clientFd)
            DispatchQueue.main.async { [weak device] in
                guard let device else {
                    pair.teardown()
                    return
                }
                device.connect(toPort: guestPort) { result in
                    switch result {
                    case .success(let connection):
                        pair.installVsock(connection)
                    case .failure(let error):
                        status("SOAK_VM_HOST_STREAM_ERROR: vsock connect \(guestPort): \(error)")
                        pair.teardown()
                    }
                }
            }
        }
    }

    // Runs on main (called from requestStop). Cancels TCP accept sources,
    // removes VZ listeners, and tears down every registered pair including
    // pending ones. Completions landing afterwards see closed pairs and
    // discard their fresh endpoints.
    func shutdownAll() {
        dispatchPrecondition(condition: .onQueue(.main))
        lock.lock()
        closed = true
        let sources = tcpSources
        tcpSources = []
        let currentPairs = Array(pairs.values)
        let device = socketDevice
        socketDevice = nil
        let outboundPorts = Array(config.outbound.keys)
        lock.unlock()
        for source in sources {
            source.cancel()  // cancel handler closes the listen fd
        }
        if let device {
            for port in outboundPorts {
                device.removeSocketListener(forPort: port)
            }
        }
        for pair in currentPairs {
            pair.teardown()
        }
    }
}

guard CommandLine.arguments.count == 7 else {
    fputs("usage: GatewayVM KERNEL ROOT_DISK DISK_A DISK_B RUN_ID ROUTES_JSON_PATH\n", stderr)
    exit(2)
}

let kernelPath = CommandLine.arguments[1]
let rootPath = CommandLine.arguments[2]
let diskAPath = CommandLine.arguments[3]
let diskBPath = CommandLine.arguments[4]
let runID = CommandLine.arguments[5]
let routesPath = CommandLine.arguments[6]

guard runID.range(of: "^[A-Za-z0-9]{6}$", options: .regularExpression) != nil else {
    configError("RUN_ID must match [A-Za-z0-9]{6}")
}
let routes = parseRoutes(loadRoutesFile(routesPath))

let mib = Int64(1024 * 1024)
let kernelURL = requireRegularFile(kernelPath, "KERNEL")
let rootURL = requireImage(rootPath, "ROOT_DISK", minBytes: 32 * mib, maxBytes: 512 * mib)
let diskAURL = requireImage(diskAPath, "DISK_A", minBytes: 128 * mib, maxBytes: 2048 * mib)
let diskBURL = requireImage(diskBPath, "DISK_B", minBytes: 128 * mib, maxBytes: 2048 * mib)

let resolvedPaths = [kernelURL, rootURL, diskAURL, diskBURL].map(\.path)
guard Set(resolvedPaths).count == resolvedPaths.count else {
    configError("image paths must be distinct")
}
let identities = [kernelURL, rootURL, diskAURL, diskBURL].map { "\(deviceInode($0).0):\(deviceInode($0).1)" }
guard Set(identities).count == identities.count else {
    configError("image (device,inode) identities must be distinct")
}

let rootID = "soak-\(runID)-r"
let diskAID = "soak-\(runID)-a"
let diskBID = "soak-\(runID)-b"
for identifier in [rootID, diskAID, diskBID] {
    guard identifier.utf8.count <= 20, identifier.allSatisfy(\.isASCII) else {
        configError("blockDeviceIdentifier must be at most 20 ASCII bytes")
    }
}

let loader = VZLinuxBootLoader(kernelURL: kernelURL)
loader.commandLine = "console=hvc0 root=/dev/vda ro init=/init soak_run=\(runID) soak_phase=worker"

let configuration = VZVirtualMachineConfiguration()
configuration.platform = VZGenericPlatformConfiguration()
configuration.bootLoader = loader
// 600tps ingest plus checkpoint/verify/upload inside one guest needs real
// headroom: at 512MiB/1CPU the binlog-server was oom-killed ~2min into a
// round-2 window (blocker ck0006). 2GiB/2CPU stays tiny for the host and
// the VM is power-killed after each probe.
configuration.cpuCount = 2
configuration.memorySize = 2 * 1024 * 1024 * 1024
let serial = VZVirtioConsoleDeviceSerialPortConfiguration()
serial.attachment = VZFileHandleSerialPortAttachment(
    fileHandleForReading: nil, fileHandleForWriting: FileHandle.standardOutput)
configuration.serialPorts = [serial]
configuration.socketDevices = [VZVirtioSocketDeviceConfiguration()]
configuration.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]

var vm: VZVirtualMachine!
let bridge = Bridge(config: routes)

func requestStop(exitCode: Int32, label: String) {
    dispatchPrecondition(condition: .onQueue(.main))
    if terminating { return }
    terminating = true
    hostInitiatedExitCode = exitCode
    status(label)
    bridge.shutdownAll()
    DispatchQueue.main.asyncAfter(deadline: .now() + 5) {
        _exit(exitCode)
    }
    if vm.canStop {
        vm.stop { error in
            if let error {
                status("SOAK_VM_HOST_STOP_ERROR: \(error)")
            }
            exit(exitCode)
        }
    } else {
        exit(exitCode)
    }
}

do {
    let rootAttachment = try VZDiskImageStorageDeviceAttachment(
        url: rootURL, readOnly: true, cachingMode: .uncached, synchronizationMode: .full)
    let diskAAttachment = try VZDiskImageStorageDeviceAttachment(
        url: diskAURL, readOnly: false, cachingMode: .uncached, synchronizationMode: .full)
    let diskBAttachment = try VZDiskImageStorageDeviceAttachment(
        url: diskBURL, readOnly: false, cachingMode: .uncached, synchronizationMode: .full)
    let rootDevice = VZVirtioBlockDeviceConfiguration(attachment: rootAttachment)
    rootDevice.blockDeviceIdentifier = rootID
    let diskADevice = VZVirtioBlockDeviceConfiguration(attachment: diskAAttachment)
    diskADevice.blockDeviceIdentifier = diskAID
    let diskBDevice = VZVirtioBlockDeviceConfiguration(attachment: diskBAttachment)
    diskBDevice.blockDeviceIdentifier = diskBID
    configuration.storageDevices = [rootDevice, diskADevice, diskBDevice]
    try configuration.validate()
} catch {
    status("SOAK_VM_HOST_INVALID: \(error)")
    exit(1)
}

signal(SIGPIPE, SIG_IGN)
signal(SIGINT, SIG_IGN)
signal(SIGTERM, SIG_IGN)
let sigintSource = DispatchSource.makeSignalSource(signal: SIGINT, queue: .main)
sigintSource.setEventHandler { requestStop(exitCode: 130, label: "SOAK_VM_HOST_SIGINT") }
sigintSource.resume()
let sigtermSource = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
sigtermSource.setEventHandler { requestStop(exitCode: 143, label: "SOAK_VM_HOST_SIGTERM") }
sigtermSource.resume()

let delegate = GatewayDelegate()
vm = VZVirtualMachine(configuration: configuration)
vm.delegate = delegate
vm.start { result in
    dispatchPrecondition(condition: .onQueue(.main))
    switch result {
    case .failure(let error):
        status("SOAK_VM_HOST_START_FAILED: \(error)")
        exit(1)
    case .success:
        status("SOAK_VM_HOST_STARTED")
        guard let socketDevice = vm.socketDevices.first as? VZVirtioSocketDevice else {
            status("SOAK_VM_HOST_BRIDGE_ERROR: no VZVirtioSocketDevice")
            requestStop(exitCode: 1, label: "SOAK_VM_HOST_BRIDGE_ERROR")
            return
        }
        guard bridge.startInbound(on: socketDevice) else {
            requestStop(exitCode: 1, label: "SOAK_VM_HOST_BRIDGE_ERROR")
            return
        }
        bridge.attach(socketDevice)
        bridge.resumeInbound()
        status("SOAK_VM_HOST_BRIDGE_READY")
    }
}
DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(routes.timeoutSeconds)) {
    requestStop(exitCode: 124, label: "SOAK_VM_HOST_TIMEOUT")
}
dispatchMain()
