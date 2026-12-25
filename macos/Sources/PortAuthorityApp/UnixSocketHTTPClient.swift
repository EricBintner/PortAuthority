import Darwin
import Foundation

enum UnixSocketHTTPError: Error, LocalizedError {
    case invalidSocketPath(String)
    case socketCreationFailed(String)
    case setsockoptFailed(String, String)
    case connectFailed(String, String)
    case writeFailed(String)
    case readFailed(String)
    case invalidResponse(String)

    var errorDescription: String? {
        switch self {
        case .invalidSocketPath(let path):
            return "Invalid Unix socket path: \(path)"
        case .socketCreationFailed(let reason):
            return "Failed to create Unix socket: \(reason)"
        case .setsockoptFailed(let option, let reason):
            return "Failed to set socket option \(option): \(reason)"
        case .connectFailed(let path, let reason):
            return "Failed to connect to Unix socket \(path): \(reason)"
        case .writeFailed(let reason):
            return "Failed to write HTTP request over Unix socket: \(reason)"
        case .readFailed(let reason):
            return "Failed to read HTTP response over Unix socket: \(reason)"
        case .invalidResponse(let reason):
            return "Invalid HTTP response over Unix socket: \(reason)"
        }
    }
}

struct UnixSocketHTTPClient: Sendable {
    let socketPath: String
    let timeoutSeconds: Int

    init(socketPath: String, timeoutSeconds: Int = 2) {
        self.socketPath = socketPath
        self.timeoutSeconds = timeoutSeconds
    }

    func request(method: String, path: String, body: Data? = nil) throws -> (statusCode: Int, body: Data) {
        var addr = sockaddr_un()
        let pathBytes = Array(socketPath.utf8)
        let maxPathLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard !pathBytes.isEmpty,
              !pathBytes.contains(0),
              pathBytes.count < maxPathLen
        else {
            throw UnixSocketHTTPError.invalidSocketPath(socketPath)
        }

        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw UnixSocketHTTPError.socketCreationFailed(Self.errnoString())
        }
        defer { Darwin.close(fd) }

        var noSigPipe: Int32 = 1
        guard Darwin.setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size)) == 0 else {
            throw UnixSocketHTTPError.setsockoptFailed("SO_NOSIGPIPE", Self.errnoString())
        }

        var timeout = timeval(tv_sec: timeoutSeconds, tv_usec: 0)
        let timeoutSize = socklen_t(MemoryLayout<timeval>.size)
        guard Darwin.setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, timeoutSize) == 0 else {
            throw UnixSocketHTTPError.setsockoptFailed("SO_SNDTIMEO", Self.errnoString())
        }
        guard Darwin.setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, timeoutSize) == 0 else {
            throw UnixSocketHTTPError.setsockoptFailed("SO_RCVTIMEO", Self.errnoString())
        }

        addr.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: UInt8.self, capacity: maxPathLen) { buf in
                buf.initialize(repeating: 0, count: maxPathLen)
                for (idx, byte) in pathBytes.enumerated() {
                    buf[idx] = byte
                }
            }
        }

        let connectResult = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockAddrPtr in
                Darwin.connect(fd, sockAddrPtr, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard connectResult == 0 else {
            throw UnixSocketHTTPError.connectFailed(socketPath, Self.errnoString())
        }

        let payload = body ?? Data()
        let requestPath = path.hasPrefix("/") ? path : "/\(path)"
        let headers = "\(method) \(requestPath) HTTP/1.0\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: \(payload.count)\r\n\r\n"
        var requestData = Data(headers.utf8)
        requestData.append(payload)

        try Self.writeAll(fd: fd, data: requestData)
        let rawResponse = try Self.readAll(fd: fd)
        return try Self.parseHTTPResponse(rawResponse)
    }

    private static func writeAll(fd: Int32, data: Data) throws {
        try data.withUnsafeBytes { rawBuffer in
            guard let base = rawBuffer.baseAddress else { return }
            var totalSent = 0
            while totalSent < rawBuffer.count {
                let sent = Darwin.send(fd, base.advanced(by: totalSent), rawBuffer.count - totalSent, 0)
                if sent < 0 {
                    if errno == EINTR { continue }
                    throw UnixSocketHTTPError.writeFailed(errnoString())
                }
                if sent == 0 {
                    throw UnixSocketHTTPError.writeFailed("peer closed connection")
                }
                totalSent += sent
            }
        }
    }

    private static func readAll(fd: Int32) throws -> Data {
        var result = Data()
        let chunkSize = 16 * 1024
        let maxBytes = 32 * 1024 * 1024
        var buffer = [UInt8](repeating: 0, count: chunkSize)

        while true {
            let received = buffer.withUnsafeMutableBytes { rawBuffer -> Int in
                guard let base = rawBuffer.baseAddress else { return 0 }
                return Darwin.recv(fd, base, chunkSize, 0)
            }
            if received < 0 {
                if errno == EINTR { continue }
                throw UnixSocketHTTPError.readFailed(errnoString())
            }
            if received == 0 {
                break
            }
            result.append(buffer, count: received)
            if result.count > maxBytes {
                throw UnixSocketHTTPError.invalidResponse("response exceeded \(maxBytes) bytes")
            }
        }
        return result
    }

    private static func parseHTTPResponse(_ raw: Data) throws -> (statusCode: Int, body: Data) {
        let crlfSeparator = Data("\r\n\r\n".utf8)
        let lfSeparator = Data("\n\n".utf8)

        let headerData: Data
        let rawBody: Data
        if let range = raw.range(of: crlfSeparator) {
            headerData = raw.subdata(in: 0..<range.lowerBound)
            rawBody = raw.subdata(in: range.upperBound..<raw.endIndex)
        } else if let range = raw.range(of: lfSeparator) {
            headerData = raw.subdata(in: 0..<range.lowerBound)
            rawBody = raw.subdata(in: range.upperBound..<raw.endIndex)
        } else {
            throw UnixSocketHTTPError.invalidResponse("missing HTTP header terminator")
        }

        guard let headerText = String(data: headerData, encoding: .utf8) ?? String(data: headerData, encoding: .isoLatin1) else {
            throw UnixSocketHTTPError.invalidResponse("unreadable HTTP headers")
        }

        let lines = headerText
            .components(separatedBy: "\n")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }

        guard let statusLine = lines.first else {
            throw UnixSocketHTTPError.invalidResponse("missing HTTP status line")
        }
        let parts = statusLine.split(separator: " ", omittingEmptySubsequences: true)
        guard parts.count >= 2, let statusCode = Int(parts[1]) else {
            throw UnixSocketHTTPError.invalidResponse("malformed status line: \(statusLine)")
        }

        var isChunked = false
        for line in lines.dropFirst() {
            guard let colon = line.firstIndex(of: ":") else { continue }
            let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
            let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces).lowercased()
            if name == "transfer-encoding" && value.contains("chunked") {
                isChunked = true
            }
        }

        let body = isChunked ? try decodeChunked(rawBody) : rawBody
        return (statusCode: statusCode, body: body)
    }

    private static func decodeChunked(_ data: Data) throws -> Data {
        var decoded = Data()
        var index = data.startIndex
        let crlf = Data("\r\n".utf8)

        while index < data.endIndex {
            guard let lineEnd = data.range(of: crlf, in: index..<data.endIndex) else {
                throw UnixSocketHTTPError.invalidResponse("unterminated chunk size line")
            }
            let sizeLineData = data.subdata(in: index..<lineEnd.lowerBound)
            guard let sizeLine = String(data: sizeLineData, encoding: .ascii) else {
                throw UnixSocketHTTPError.invalidResponse("non-ASCII chunk size")
            }
            let hexPart = sizeLine.split(separator: ";", maxSplits: 1)[0].trimmingCharacters(in: .whitespaces)
            guard let chunkLength = Int(hexPart, radix: 16), chunkLength >= 0 else {
                throw UnixSocketHTTPError.invalidResponse("invalid chunk size: \(sizeLine)")
            }
            if chunkLength == 0 {
                break
            }
            let chunkStart = lineEnd.upperBound
            guard let chunkEnd = data.index(chunkStart, offsetBy: chunkLength, limitedBy: data.endIndex) else {
                throw UnixSocketHTTPError.invalidResponse("truncated chunk payload")
            }
            decoded.append(data.subdata(in: chunkStart..<chunkEnd))
            guard let afterChunk = data.index(chunkEnd, offsetBy: 2, limitedBy: data.endIndex) else {
                throw UnixSocketHTTPError.invalidResponse("missing chunk CRLF trailer")
            }
            index = afterChunk
        }
        return decoded
    }

    private static func errnoString() -> String {
        String(cString: strerror(errno))
    }
}
