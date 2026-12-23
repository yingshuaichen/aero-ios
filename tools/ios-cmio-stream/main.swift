import AVFoundation
import CoreImage
import CoreMedia
import CoreMediaIO
import CoreVideo
import Foundation
import VideoToolbox

// AeroTest macOS CoreMediaIO 60fps Zero-Signing iOS Video + Audio Stream & Snapshot Helper
//
// Uses 100% public Apple macOS frameworks (CoreMediaIO, AVFoundation, CoreImage, VideoToolbox)
// to capture USB-connected iPhone / iPad screens at 60fps + 48kHz stereo PCM audio with ZERO signing,
// ZERO WDA, ZERO Developer Mode, and ZERO Apple ID requirements.
//
// Wire output on stdout (stream mode): length-prefixed AeroTest v1 binary frames
//   [4B uint32 BE frameLen][12B AeroTest header + payload]
// Header (12 bytes, matches packages/protocol/go/frame.go):
//   [0] Version (0x01), [1] Type (u8), [2..3] Flags (u16 BE), [4..11] TimestampUs (u64 BE)
// Frame types:
//   0x04 FrameScreenMeta    (Flags=rotation u16; 8B payload: codedW u16, codedH u16, physW u16, physH u16)
//   0x01 FrameVideoConfig   (Annex-B SPS + PPS)
//   0x02 FrameVideoKeyframe (Annex-B IDR)
//   0x03 FrameVideoPFrame   (Annex-B non-IDR)
//   0x08 FrameAudioConfig   (8B payload: sampleRate u32 BE, channels u16 BE, codec=1 u16 BE)
//   0x09 FrameAudioPacket   (raw interleaved PCM S16LE audio samples)

private let protocolVersion: UInt8 = 0x01
private let frameTypeVideoConfig: UInt8 = 0x01
private let frameTypeVideoKeyframe: UInt8 = 0x02
private let frameTypeVideoPFrame: UInt8 = 0x03
private let frameTypeScreenMeta: UInt8 = 0x04
private let frameTypeAudioConfig: UInt8 = 0x08
private let frameTypeAudioPacket: UInt8 = 0x09
private let audioCodecPCMS16LE: UInt16 = 1

private let annexBStartCode: [UInt8] = [0x00, 0x00, 0x00, 0x01]
private let isrMediaSubType: FourCharCode = 0x69737220 // 'isr ' (Apple iOS Screen Recording)

private func enableCoreMediaIOScreenCaptureDevices() {
    var allow: UInt32 = 1
    var prop = CMIOObjectPropertyAddress(
        mSelector: CMIOObjectPropertySelector(kCMIOHardwarePropertyAllowScreenCaptureDevices),
        mScope: CMIOObjectPropertyScope(kCMIOObjectPropertyScopeGlobal),
        mElement: CMIOObjectPropertyElement(kCMIOObjectPropertyElementMain)
    )
    _ = CMIOObjectSetPropertyData(
        CMIOObjectID(kCMIOObjectSystemObject),
        &prop,
        0,
        nil,
        UInt32(MemoryLayout<UInt32>.size),
        &allow
    )
}

private func normalizeUDID(_ raw: String) -> String {
    return raw.trimmingCharacters(in: .whitespacesAndNewlines)
        .replacingOccurrences(of: "-", with: "")
        .lowercased()
}

private func normalizeName(_ raw: String) -> String {
    let lowered = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    var scalars = String.UnicodeScalarView()
    for s in lowered.unicodeScalars {
        if CharacterSet.alphanumerics.contains(s) || s.value > 127 {
            scalars.append(s)
        }
    }
    return String(scalars)
}

private func isIOSScreenCaptureDevice(_ dev: AVCaptureDevice) -> Bool {
    if dev.formats.contains(where: { CMFormatDescriptionGetMediaSubType($0.formatDescription) == isrMediaSubType }) {
        return true
    }
    return dev.hasMediaType(.muxed) && dev.modelID.lowercased().contains("ios")
}

private func findMatchingDevice(_ devices: [AVCaptureDevice], targetUDID: String, targetName: String) -> AVCaptureDevice? {
    let wantUDID = normalizeUDID(targetUDID)
    if !wantUDID.isEmpty, let exact = devices.first(where: { normalizeUDID($0.uniqueID) == wantUDID }) {
        return exact
    }
    let wantNameRaw = targetName.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    let wantNameNorm = normalizeName(targetName)
    if !wantNameRaw.isEmpty {
        if let exactRaw = devices.first(where: { $0.localizedName.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == wantNameRaw }) {
            return exactRaw
        }
        if !wantNameNorm.isEmpty, let exactNorm = devices.first(where: { normalizeName($0.localizedName) == wantNameNorm }) {
            return exactNorm
        }
        if !wantNameNorm.isEmpty, let partial = devices.first(where: {
            let dn = normalizeName($0.localizedName)
            return !dn.isEmpty && (dn.contains(wantNameNorm) || wantNameNorm.contains(dn))
        }) {
            return partial
        }
    }
    // On macOS 15+/26+, CoreMediaIO uses a privacy-scoped UUID instead of the ECID UDID.
    // When strictly one USB 'isr ' iOS screen capture device is attached, match it unambiguously.
    if devices.count == 1 {
        return devices[0]
    }
    return nil
}

private func discoverIOSCaptureDevices(targetUDID: String = "", targetName: String = "") -> [AVCaptureDevice] {
    enableCoreMediaIOScreenCaptureDevices()

    let deviceTypes: [AVCaptureDevice.DeviceType]
    if #available(macOS 14.0, *) {
        deviceTypes = [.external]
    } else {
        deviceTypes = [.externalUnknown]
    }

    let queryOnce = { () -> [AVCaptureDevice] in
        let session = AVCaptureDevice.DiscoverySession(
            deviceTypes: deviceTypes,
            mediaType: .muxed,
            position: .unspecified
        )
        var found: [AVCaptureDevice] = []
        var seen = Set<String>()
        for dev in session.devices where isIOSScreenCaptureDevice(dev) {
            if !seen.contains(dev.uniqueID) {
                seen.insert(dev.uniqueID)
                found.append(dev)
            }
        }
        return found
    }

    // CoreMediaIO DAL plugin registers USB iOS devices asynchronously after AllowScreenCaptureDevices=1.
    // Returns immediately (<=30ms) once the target device appears; allows up to 3.0s for cold DAL wakeup.
    let hasTarget = !targetUDID.isEmpty || !targetName.isEmpty
    let deadline = Date(timeIntervalSinceNow: hasTarget ? 3.0 : 0.9)
    var found = queryOnce()
    while Date() < deadline {
        if hasTarget, findMatchingDevice(found, targetUDID: targetUDID, targetName: targetName) != nil {
            return found
        }
        RunLoop.current.run(until: Date(timeIntervalSinceNow: 0.03))
        found = queryOnce()
    }
    return found
}

private func listDevicesJSON() {
    let devices = discoverIOSCaptureDevices()
    let items: [[String: String]] = devices.map { dev in
        [
            "udid": dev.uniqueID,
            "name": dev.localizedName,
            "modelID": dev.modelID,
            "manufacturer": dev.manufacturer,
        ]
    }
    if let data = try? JSONSerialization.data(withJSONObject: items, options: []),
       let str = String(data: data, encoding: .utf8)
    {
        print(str)
    } else {
        print("[]")
    }
}

private final class StopFlag {
    private let lock = NSLock()
    private var flag = false

    func markStopping() {
        lock.lock()
        flag = true
        lock.unlock()
    }

    var isStopping: Bool {
        lock.lock()
        let v = flag
        lock.unlock()
        return v
    }
}

private let stopFlag = StopFlag()

private func writeRawStdout(_ data: Data) {
    if stopFlag.isStopping { return }
    data.withUnsafeBytes { rawBuf in
        guard let base = rawBuf.baseAddress else { return }
        var offset = 0
        while offset < data.count {
            if stopFlag.isStopping { return }
            let n = Darwin.write(STDOUT_FILENO, base.advanced(by: offset), data.count - offset)
            if n <= 0 {
                if errno == EINTR { continue }
                _exit(0)
            }
            offset += n
        }
    }
}

private final class BinaryFrameWriter {
    private let lock = NSLock()

    func writeAeroTestFrame(type: UInt8, flags: UInt16, timestampUs: UInt64, payload: Data) {
        let headerLen = 12
        let aeroLen = headerLen + payload.count
        var packet = Data(capacity: 4 + aeroLen)

        var outerLenBE = UInt32(aeroLen).bigEndian
        withUnsafeBytes(of: &outerLenBE) { packet.append(contentsOf: $0) }

        // AeroTest v1 12-byte binary header (matches packages/protocol/go/frame.go):
        // [0] ProtocolVersion (0x01), [1] Type (u8), [2..3] Flags (u16 BE), [4..11] TimestampUs (u64 BE)
        packet.append(protocolVersion)
        packet.append(type)
        var flagsBE = flags.bigEndian
        withUnsafeBytes(of: &flagsBE) { packet.append(contentsOf: $0) }
        var tsBE = timestampUs.bigEndian
        withUnsafeBytes(of: &tsBE) { packet.append(contentsOf: $0) }
        packet.append(payload)

        lock.lock()
        defer { lock.unlock() }
        writeRawStdout(packet)
    }

    func writeScreenMeta(rotation: UInt16, codedW: UInt16, codedH: UInt16, physW: UInt16, physH: UInt16) {
        var pl = Data(capacity: 8)
        for val in [codedW, codedH, physW, physH] {
            var be = val.bigEndian
            withUnsafeBytes(of: &be) { pl.append(contentsOf: $0) }
        }
        let nowUs = UInt64(Date().timeIntervalSince1970 * 1_000_000)
        writeAeroTestFrame(type: frameTypeScreenMeta, flags: rotation, timestampUs: nowUs, payload: pl)
    }

    func writeAudioConfig(sampleRate: UInt32, channels: UInt16) {
        var pl = Data(capacity: 8)
        var srBE = sampleRate.bigEndian
        var chBE = channels.bigEndian
        var codecBE = audioCodecPCMS16LE.bigEndian
        withUnsafeBytes(of: &srBE) { pl.append(contentsOf: $0) }
        withUnsafeBytes(of: &chBE) { pl.append(contentsOf: $0) }
        withUnsafeBytes(of: &codecBE) { pl.append(contentsOf: $0) }
        let nowUs = UInt64(Date().timeIntervalSince1970 * 1_000_000)
        writeAeroTestFrame(type: frameTypeAudioConfig, flags: 0, timestampUs: nowUs, payload: pl)
    }

    func writeAudioPacket(timestampUs: UInt64, pcmBytes: Data) {
        writeAeroTestFrame(type: frameTypeAudioPacket, flags: 0, timestampUs: timestampUs, payload: pcmBytes)
    }
}

private final class H264Encoder {
    private let writer: BinaryFrameWriter
    private let lock = NSLock()
    private let configLock = NSLock()
    private var session: VTCompressionSession?
    private var encodedW: Int32 = 0
    private var encodedH: Int32 = 0
    private var sourceW: Int32 = 0
    private var sourceH: Int32 = 0
    private var targetMaxSize: Int32
    private var targetBitrate: Int32
    private var targetFPS: Int32
    private var forceNextKeyframe: Bool = true
    private var lastConfigBytes: Data?
    private var lastPixelBuffer: CVPixelBuffer?
    private var lastPTSUs: Int64 = 0

    init(writer: BinaryFrameWriter, maxSize: Int32, bitrate: Int32, fps: Int32) {
        self.writer = writer
        self.targetMaxSize = maxSize
        self.targetBitrate = bitrate
        self.targetFPS = fps
    }

    func requestKeyframe() {
        lock.lock()
        forceNextKeyframe = true
        let cachedPB = lastPixelBuffer
        let nextPtsUs = max(lastPTSUs + 1_000, Int64(Date().timeIntervalSince1970 * 1_000_000))
        lock.unlock()
        if let pb = cachedPB {
            encode(pixelBuffer: pb, pts: CMTime(value: nextPtsUs, timescale: 1_000_000))
        }
    }

    func updateQuality(maxSize: Int32, bitrate: Int32, fps: Int32) {
        lock.lock()
        if maxSize > 0 { targetMaxSize = maxSize }
        if bitrate > 0 { targetBitrate = bitrate }
        if fps > 0 { targetFPS = min(max(fps, 10), 60) }
        teardownLocked()
        forceNextKeyframe = true
        let cachedPB = lastPixelBuffer
        let nextPtsUs = max(lastPTSUs + 1_000, Int64(Date().timeIntervalSince1970 * 1_000_000))
        lock.unlock()
        if let pb = cachedPB {
            encode(pixelBuffer: pb, pts: CMTime(value: nextPtsUs, timescale: 1_000_000))
        }
    }

    func close() {
        lock.lock()
        teardownLocked()
        lock.unlock()
    }

    private func teardownLocked() {
        if let s = session {
            VTCompressionSessionInvalidate(s)
            session = nil
        }
        encodedW = 0
        encodedH = 0
        configLock.lock()
        lastConfigBytes = nil
        configLock.unlock()
    }

    private func computeEncodedDims(srcW: Int32, srcH: Int32, maxShort: Int32) -> (Int32, Int32) {
        var outW = srcW
        var outH = srcH
        if maxShort > 0 {
            let shorter = min(srcW, srcH)
            if shorter > maxShort {
                let scale = Double(maxShort) / Double(shorter)
                outW = Int32((Double(srcW) * scale).rounded())
                outH = Int32((Double(srcH) * scale).rounded())
            }
        }
        outW = max(128, (outW / 16) * 16)
        outH = max(128, (outH / 16) * 16)
        return (outW, outH)
    }

    private func ensureSessionLocked(srcW: Int32, srcH: Int32) -> VTCompressionSession? {
        let (wantW, wantH) = computeEncodedDims(srcW: srcW, srcH: srcH, maxShort: targetMaxSize)
        if let existing = session, encodedW == wantW, encodedH == wantH, sourceW == srcW, sourceH == srcH {
            return existing
        }
        teardownLocked()

        var newSession: VTCompressionSession?
        let status = VTCompressionSessionCreate(
            allocator: kCFAllocatorDefault,
            width: wantW,
            height: wantH,
            codecType: kCMVideoCodecType_H264,
            encoderSpecification: nil,
            imageBufferAttributes: nil,
            compressedDataAllocator: nil,
            outputCallback: nil,
            refcon: nil,
            compressionSessionOut: &newSession
        )
        guard status == noErr, let s = newSession else {
            fputs("[aerotest-ios-cmio] VTCompressionSessionCreate failed: \(status)\n", stderr)
            return nil
        }

        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_RealTime, value: kCFBooleanTrue)
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_AllowFrameReordering, value: kCFBooleanFalse)
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_PrioritizeEncodingSpeedOverQuality, value: kCFBooleanTrue)
        // High profile (without B-frames) gives noticeably sharper UI text at lower bitrate and decodes universally in WebCodecs/MSE.
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_ProfileLevel, value: kVTProfileLevel_H264_High_AutoLevel)
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_ExpectedFrameRate, value: NSNumber(value: targetFPS))
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_MaxKeyFrameInterval, value: NSNumber(value: targetFPS * 2))
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, value: NSNumber(value: 2.0))
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_AverageBitRate, value: NSNumber(value: targetBitrate))
        let bytesPerSec = Double(targetBitrate) * 1.5 / 8.0
        let limits: [NSNumber] = [NSNumber(value: bytesPerSec), NSNumber(value: 1.0)]
        VTSessionSetProperty(s, key: kVTCompressionPropertyKey_DataRateLimits, value: limits as CFArray)
        VTCompressionSessionPrepareToEncodeFrames(s)

        session = s
        encodedW = wantW
        encodedH = wantH
        sourceW = srcW
        sourceH = srcH
        forceNextKeyframe = true

        let rot: UInt16 = wantW > wantH ? 90 : 0
        writer.writeScreenMeta(
            rotation: rot,
            codedW: UInt16(min(Int32(UInt16.max), wantW)),
            codedH: UInt16(min(Int32(UInt16.max), wantH)),
            physW: UInt16(min(Int32(UInt16.max), srcW)),
            physH: UInt16(min(Int32(UInt16.max), srcH))
        )
        return s
    }

    func encode(pixelBuffer: CVPixelBuffer, pts: CMTime) {
        let srcW = Int32(CVPixelBufferGetWidth(pixelBuffer))
        let srcH = Int32(CVPixelBufferGetHeight(pixelBuffer))
        guard srcW > 0, srcH > 0 else { return }

        var ptsUs: Int64
        if pts.isValid && pts.timescale > 0 {
            ptsUs = Int64(max(0, CMTimeGetSeconds(pts) * 1_000_000.0))
        } else {
            ptsUs = Int64(Date().timeIntervalSince1970 * 1_000_000)
        }

        lock.lock()
        if ptsUs <= lastPTSUs {
            ptsUs = lastPTSUs + 1_000
        }
        lastPTSUs = ptsUs
        lastPixelBuffer = pixelBuffer
        guard let s = ensureSessionLocked(srcW: srcW, srcH: srcH) else {
            lock.unlock()
            return
        }
        let wantKey = forceNextKeyframe
        forceNextKeyframe = false
        var frameProps: CFDictionary?
        if wantKey {
            let dict: [CFString: Any] = [kVTEncodeFrameOptionKey_ForceKeyFrame: true]
            frameProps = dict as CFDictionary
        }

        let validPTS = CMTime(value: ptsUs, timescale: 1_000_000)
        let wirePtsUs = UInt64(ptsUs)
        let writerRef = self.writer

        // Hold lock across frame submission so concurrent updateQuality/teardown cannot invalidate `s` mid-call.
        // handleEncodedSample only acquires configLock (never lock), so synchronous callbacks cannot deadlock.
        let status = VTCompressionSessionEncodeFrame(
            s,
            imageBuffer: pixelBuffer,
            presentationTimeStamp: validPTS,
            duration: .invalid,
            frameProperties: frameProps,
            infoFlagsOut: nil
        ) { [weak self] encodeStatus, _, sampleBuffer in
            guard encodeStatus == noErr, let sb = sampleBuffer, CMSampleBufferDataIsReady(sb) else {
                return
            }
            self?.handleEncodedSample(sb, ptsUs: wirePtsUs, writer: writerRef)
        }
        lock.unlock()
        if status != noErr {
            fputs("[aero-ios-cmio] encode frame error: \(status)\n", stderr)
        }
    }

    private func handleEncodedSample(_ sampleBuffer: CMSampleBuffer, ptsUs: UInt64, writer: BinaryFrameWriter) {
        var isKeyframe = false
        if let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: false) as? [[CFString: Any]],
           let first = attachments.first
        {
            let notSync = (first[kCMSampleAttachmentKey_NotSync] as? Bool) ?? false
            isKeyframe = !notSync
        }

        if isKeyframe, let formatDesc = CMSampleBufferGetFormatDescription(sampleBuffer) {
            var configData = Data()
            var paramCount: Int = 0
            CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                formatDesc,
                parameterSetIndex: 0,
                parameterSetPointerOut: nil,
                parameterSetSizeOut: nil,
                parameterSetCountOut: &paramCount,
                nalUnitHeaderLengthOut: nil
            )
            for idx in 0..<paramCount {
                var ptr: UnsafePointer<UInt8>?
                var size: Int = 0
                let st = CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                    formatDesc,
                    parameterSetIndex: idx,
                    parameterSetPointerOut: &ptr,
                    parameterSetSizeOut: &size,
                    parameterSetCountOut: nil,
                    nalUnitHeaderLengthOut: nil
                )
                if st == noErr, let p = ptr, size > 0 {
                    configData.append(contentsOf: annexBStartCode)
                    configData.append(p, count: size)
                }
            }
            if !configData.isEmpty {
                configLock.lock()
                let changed = lastConfigBytes != configData
                if changed {
                    lastConfigBytes = configData
                }
                configLock.unlock()
                if changed {
                    writer.writeAeroTestFrame(type: frameTypeVideoConfig, flags: 0, timestampUs: ptsUs, payload: configData)
                }
            }
        }

        guard let blockBuf = CMSampleBufferGetDataBuffer(sampleBuffer) else { return }
        var totalLen: Int = 0
        var dataPtr: UnsafeMutablePointer<Int8>?
        guard CMBlockBufferGetDataPointer(blockBuf, atOffset: 0, lengthAtOffsetOut: nil, totalLengthOut: &totalLen, dataPointerOut: &dataPtr) == kCMBlockBufferNoErr,
              let base = dataPtr, totalLen > 4
        else { return }

        var annexB = Data(capacity: totalLen + 16)
        var offset = 0
        let rawU8 = UnsafeRawPointer(base).assumingMemoryBound(to: UInt8.self)
        while offset + 4 <= totalLen {
            let naluLen = Int(
                (UInt32(rawU8[offset]) << 24)
                    | (UInt32(rawU8[offset + 1]) << 16)
                    | (UInt32(rawU8[offset + 2]) << 8)
                    | UInt32(rawU8[offset + 3])
            )
            offset += 4
            if naluLen <= 0 || offset + naluLen > totalLen {
                break
            }
            annexB.append(contentsOf: annexBStartCode)
            annexB.append(rawU8.advanced(by: offset), count: naluLen)
            offset += naluLen
        }
        guard !annexB.isEmpty else { return }

        let fType: UInt8 = isKeyframe ? frameTypeVideoKeyframe : frameTypeVideoPFrame
        let flags: UInt16 = isKeyframe ? 1 : 0
        writer.writeAeroTestFrame(type: fType, flags: flags, timestampUs: ptsUs, payload: annexB)
    }
}

private final class VideoCaptureDelegate: NSObject, AVCaptureVideoDataOutputSampleBufferDelegate {
    private let encoder: H264Encoder
    private let intervalLock = NSLock()
    private var minFrameIntervalSec: Double
    private var lastAcceptedPtsSec: Double = -1.0

    init(encoder: H264Encoder, fps: Int32) {
        self.encoder = encoder
        // At 60fps, pass every CoreMediaIO VSync frame directly with zero jitter dropping.
        self.minFrameIntervalSec = (fps > 0 && fps < 60) ? (1.0 / Double(fps)) * 0.90 : 0.0
    }

    func updateFPS(_ fps: Int32) {
        intervalLock.lock()
        minFrameIntervalSec = (fps > 0 && fps < 60) ? (1.0 / Double(fps)) * 0.90 : 0.0
        intervalLock.unlock()
    }

    func captureOutput(_ output: AVCaptureOutput, didOutput sampleBuffer: CMSampleBuffer, from connection: AVCaptureConnection) {
        if stopFlag.isStopping { return }
        guard let pb = CMSampleBufferGetImageBuffer(sampleBuffer) else { return }
        let pts = CMSampleBufferGetPresentationTimeStamp(sampleBuffer)
        intervalLock.lock()
        let interval = minFrameIntervalSec
        intervalLock.unlock()
        if interval > 0 {
            let ptsSec = pts.isValid ? CMTimeGetSeconds(pts) : Date().timeIntervalSince1970
            if lastAcceptedPtsSec >= 0 && (ptsSec - lastAcceptedPtsSec) < interval {
                return
            }
            lastAcceptedPtsSec = ptsSec
        }
        encoder.encode(pixelBuffer: pb, pts: pts)
    }
}

private final class AudioCaptureDelegate: NSObject, AVCaptureAudioDataOutputSampleBufferDelegate {
    private let writer: BinaryFrameWriter
    private let lock = NSLock()
    private var sentSampleRate: UInt32 = 0
    private var sentChannels: UInt16 = 0

    init(writer: BinaryFrameWriter) {
        self.writer = writer
    }

    func resendConfigIfKnown() {
        lock.lock()
        let sr = sentSampleRate
        let ch = sentChannels
        lock.unlock()
        if sr > 0 && ch > 0 {
            writer.writeAudioConfig(sampleRate: sr, channels: ch)
        }
    }

    func captureOutput(_ output: AVCaptureOutput, didOutput sampleBuffer: CMSampleBuffer, from connection: AVCaptureConnection) {
        if stopFlag.isStopping { return }
        guard CMSampleBufferDataIsReady(sampleBuffer),
              let fmtDesc = CMSampleBufferGetFormatDescription(sampleBuffer),
              let asbdPtr = CMAudioFormatDescriptionGetStreamBasicDescription(fmtDesc)
        else { return }

        let asbd = asbdPtr.pointee
        let sr = UInt32(max(8000, asbd.mSampleRate.rounded()))
        let ch = UInt16(max(1, min(8, asbd.mChannelsPerFrame)))

        lock.lock()
        let needConfig = (sr != sentSampleRate || ch != sentChannels)
        if needConfig {
            sentSampleRate = sr
            sentChannels = ch
        }
        lock.unlock()

        if needConfig {
            writer.writeAudioConfig(sampleRate: sr, channels: ch)
        }

        guard let blockBuf = CMSampleBufferGetDataBuffer(sampleBuffer) else { return }
        var totalLen: Int = 0
        var dataPtr: UnsafeMutablePointer<Int8>?
        guard CMBlockBufferGetDataPointer(blockBuf, atOffset: 0, lengthAtOffsetOut: nil, totalLengthOut: &totalLen, dataPointerOut: &dataPtr) == kCMBlockBufferNoErr,
              let base = dataPtr, totalLen >= 2
        else { return }

        let pts = CMSampleBufferGetPresentationTimeStamp(sampleBuffer)
        let ptsUs: UInt64
        if pts.isValid && pts.timescale > 0 {
            ptsUs = UInt64(max(0, CMTimeGetSeconds(pts) * 1_000_000.0))
        } else {
            ptsUs = UInt64(Date().timeIntervalSince1970 * 1_000_000)
        }

        let pcmData = Data(bytes: base, count: totalLen)
        writer.writeAudioPacket(timestampUs: ptsUs, pcmBytes: pcmData)
    }
}

private final class SnapshotCaptureDelegate: NSObject, AVCaptureVideoDataOutputSampleBufferDelegate {
    private let maxSize: Int
    private let quality: CGFloat
    private let ciContext = CIContext(options: [.useSoftwareRenderer: false])
    private let lock = NSLock()
    private var captured = false
    private let onDone: (Data?) -> Void

    init(maxSize: Int, quality: Int, onDone: @escaping (Data?) -> Void) {
        self.maxSize = maxSize
        self.quality = CGFloat(min(max(quality, 30), 98)) / 100.0
        self.onDone = onDone
    }

    func captureOutput(_ output: AVCaptureOutput, didOutput sampleBuffer: CMSampleBuffer, from connection: AVCaptureConnection) {
        lock.lock()
        if captured {
            lock.unlock()
            return
        }
        captured = true
        lock.unlock()

        guard let pb = CMSampleBufferGetImageBuffer(sampleBuffer) else {
            onDone(nil)
            return
        }
        var ciImg = CIImage(cvPixelBuffer: pb)
        let srcW = ciImg.extent.width
        let srcH = ciImg.extent.height
        if maxSize > 0 {
            let shorter = min(srcW, srcH)
            if shorter > CGFloat(maxSize) {
                let scale = CGFloat(maxSize) / shorter
                ciImg = ciImg.transformed(by: CGAffineTransform(scaleX: scale, y: scale))
            }
        }
        let colorSpace = CGColorSpaceCreateDeviceRGB()
        let opts: [CIImageRepresentationOption: Any] = [
            kCGImageDestinationLossyCompressionQuality as CIImageRepresentationOption: quality,
        ]
        let jpeg = ciContext.jpegRepresentation(of: ciImg, colorSpace: colorSpace, options: opts)
        onDone(jpeg)
    }
}

// --- CLI Entrypoint ---
signal(SIGPIPE, SIG_IGN)

var args = CommandLine.arguments.dropFirst()
var listMode = false
var snapshotMode = false
var enableAudio = true
var targetUDID = ""
var targetName = ""
var maxSize: Int32 = 1088
var bitrate: Int32 = 4_000_000
var fps: Int32 = 60
var jpegQuality: Int = 80

while let arg = args.first {
    args = args.dropFirst()
    switch arg {
    case "--list":
        listMode = true
    case "--snapshot":
        snapshotMode = true
    case "--no-audio":
        enableAudio = false
    case "--udid":
        if let v = args.first {
            targetUDID = v
            args = args.dropFirst()
        }
    case "--name":
        if let v = args.first {
            targetName = v
            args = args.dropFirst()
        }
    case "--max-size":
        if let v = args.first, let n = Int32(v) {
            maxSize = n
            args = args.dropFirst()
        }
    case "--bitrate":
        if let v = args.first, let n = Int32(v) {
            bitrate = n
            args = args.dropFirst()
        }
    case "--fps":
        if let v = args.first, let n = Int32(v) {
            fps = min(max(n, 10), 60)
            args = args.dropFirst()
        }
    case "--quality":
        if let v = args.first, let n = Int(v) {
            jpegQuality = n
            args = args.dropFirst()
        }
    default:
        break
    }
}

if listMode {
    listDevicesJSON()
    exit(0)
}

if targetUDID.isEmpty && targetName.isEmpty {
    fputs("Usage: aerotest-ios-cmio --list | --udid <UDID> [--name <Name>] [--snapshot] [--no-audio] [--max-size 1088] [--bitrate 4000000] [--fps 60]\n", stderr)
    exit(2)
}

let candidates = discoverIOSCaptureDevices(targetUDID: targetUDID, targetName: targetName)
guard let device = findMatchingDevice(candidates, targetUDID: targetUDID, targetName: targetName) else {
    fputs("[aerotest-ios-cmio] iOS device \(targetUDID) (\(targetName)) not found in CoreMediaIO screen capture devices (found \(candidates.count))\n", stderr)
    exit(3)
}

let captureSession = AVCaptureSession()
captureSession.beginConfiguration()

let input: AVCaptureDeviceInput
do {
    input = try AVCaptureDeviceInput(device: device)
} catch {
    fputs("[aerotest-ios-cmio] failed to open AVCaptureDeviceInput for \(targetUDID): \(error)\n", stderr)
    exit(4)
}
guard captureSession.canAddInput(input) else {
    fputs("[aerotest-ios-cmio] cannot add input for \(targetUDID)\n", stderr)
    exit(4)
}
captureSession.addInput(input)

let videoOutput = AVCaptureVideoDataOutput()
videoOutput.alwaysDiscardsLateVideoFrames = true
guard captureSession.canAddOutput(videoOutput) else {
    fputs("[aerotest-ios-cmio] cannot add AVCaptureVideoDataOutput for \(targetUDID)\n", stderr)
    exit(5)
}
captureSession.addOutput(videoOutput)

if snapshotMode {
    let snapMax = maxSize > 0 ? Int(maxSize) : 720
    let snapQueue = DispatchQueue(label: "dev.aerotest.ios.cmio.snapshot", qos: .userInteractive)
    let snapDelegate = SnapshotCaptureDelegate(maxSize: snapMax, quality: jpegQuality) { jpegData in
        captureSession.stopRunning()
        if let data = jpegData, !data.isEmpty {
            writeRawStdout(data)
            exit(0)
        }
        fputs("[aerotest-ios-cmio] snapshot failed to encode JPEG\n", stderr)
        exit(6)
    }
    videoOutput.setSampleBufferDelegate(snapDelegate, queue: snapQueue)
    captureSession.commitConfiguration()
    captureSession.startRunning()

    DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + 4.5) {
        captureSession.stopRunning()
        fputs("[aerotest-ios-cmio] snapshot timed out waiting for frame\n", stderr)
        exit(7)
    }
    withExtendedLifetime(snapDelegate) {
        RunLoop.main.run()
    }
    exit(0)
}

private let writer = BinaryFrameWriter()
private let encoder = H264Encoder(writer: writer, maxSize: maxSize, bitrate: bitrate, fps: fps)
private let videoDelegate = VideoCaptureDelegate(encoder: encoder, fps: fps)
private let videoQueue = DispatchQueue(label: "dev.aerotest.ios.cmio.video", qos: .userInteractive)
videoOutput.setSampleBufferDelegate(videoDelegate, queue: videoQueue)

private var audioDelegate: AudioCaptureDelegate?
if enableAudio {
    let audioOutput = AVCaptureAudioDataOutput()
    audioOutput.audioSettings = [
        AVFormatIDKey: kAudioFormatLinearPCM,
        AVSampleRateKey: 48_000,
        AVNumberOfChannelsKey: 2,
        AVLinearPCMBitDepthKey: 16,
        AVLinearPCMIsBigEndianKey: false,
        AVLinearPCMIsFloatKey: false,
        AVLinearPCMIsNonInterleaved: false,
    ]
    if captureSession.canAddOutput(audioOutput) {
        captureSession.addOutput(audioOutput)
        let aDel = AudioCaptureDelegate(writer: writer)
        let aQueue = DispatchQueue(label: "dev.aerotest.ios.cmio.audio", qos: .userInitiated)
        audioOutput.setSampleBufferDelegate(aDel, queue: aQueue)
        audioDelegate = aDel
    }
}

captureSession.commitConfiguration()
captureSession.startRunning()

DispatchQueue.global(qos: .utility).async {
    while let line = readLine() {
        guard let data = line.data(using: .utf8),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let cmd = obj["cmd"] as? String
        else { continue }
        switch cmd {
        case "keyframe":
            audioDelegate?.resendConfigIfKnown()
            encoder.requestKeyframe()
        case "quality":
            let ms = (obj["maxSize"] as? NSNumber)?.int32Value ?? 0
            let br = (obj["bitrate"] as? NSNumber)?.int32Value ?? 0
            let nf = (obj["fps"] as? NSNumber)?.int32Value ?? 0
            if nf > 0 { videoDelegate.updateFPS(nf) }
            encoder.updateQuality(maxSize: ms, bitrate: br, fps: nf)
        case "stop":
            stopFlag.markStopping()
            DispatchQueue.global(qos: .userInteractive).asyncAfter(deadline: .now() + 0.25) {
                _exit(0)
            }
            captureSession.stopRunning()
            encoder.close()
            _exit(0)
        default:
            break
        }
    }
    stopFlag.markStopping()
    DispatchQueue.global(qos: .userInteractive).asyncAfter(deadline: .now() + 0.25) {
        _exit(0)
    }
    captureSession.stopRunning()
    encoder.close()
    _exit(0)
}

withExtendedLifetime((videoDelegate, audioDelegate)) {
    RunLoop.main.run()
}
