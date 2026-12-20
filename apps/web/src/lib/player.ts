import type HlsType from "hls.js";
import type { StreamStatus } from "../types/protocol";

export type PlaybackTransport = "connecting" | "webrtc" | "ll-hls" | "error";

export interface PlayerStats {
  bitrateKbps: number | null;
  fps: number | null;
  width: number | null;
  height: number | null;
  rttMs: number | null;
  packetLossPct: number | null;
}

export interface RtcStatsSample {
  bytesReceived: number;
  timestampMs: number;
  packetsReceived: number;
  packetsLost: number;
}

export interface StreamPlayerHandle {
  stop: () => void;
  updateCredentials: (next: { token: string; hlsUrl?: string }) => void;
}

export interface AttachStreamPlayerOptions {
  whepUrl: string;
  hlsUrl: string;
  token: string;
  onTransport: (t: PlaybackTransport, detail?: string) => void;
  onStats?: (stats: PlayerStats | null) => void;
  getStreamStatus?: () => StreamStatus | undefined;
  /** Optional timing overrides (mainly for tests). */
  whepRetryMax?: number;
  whepRetryDelayMs?: number;
  whepConnectTimeoutMs?: number;
  iceGatherTimeoutMs?: number;
  disconnectGraceMs?: number;
  statsIntervalMs?: number;
}

/**
 * Extracts video bitrate, FPS, resolution, RTT, and packet loss from an RTCStatsReport.
 */
export function parseRtcStats(
  report: Iterable<unknown>,
  prev?: RtcStatsSample,
): { stats: PlayerStats; sample?: RtcStatsSample } {
  let bitrateKbps: number | null = null;
  let fps: number | null = null;
  let width: number | null = null;
  let height: number | null = null;
  let rttMs: number | null = null;
  let packetLossPct: number | null = null;
  let nextSample: RtcStatsSample | undefined = prev;

  const entries: Record<string, unknown>[] = [];
  for (const raw of report) {
    // Map/RTCStatsReport iteration yields [id, stat] pairs; plain arrays yield stat objects.
    const item = Array.isArray(raw) ? raw[1] : raw;
    if (item && typeof item === "object") {
      entries.push(item as Record<string, unknown>);
    }
  }

  for (const stat of entries) {
    const type = stat.type;
    if (type === "inbound-rtp" && (stat.kind === "video" || stat.mediaType === "video")) {
      if (typeof stat.framesPerSecond === "number" && Number.isFinite(stat.framesPerSecond)) {
        fps = Math.round(stat.framesPerSecond * 10) / 10;
      }
      if (typeof stat.frameWidth === "number" && stat.frameWidth > 0) {
        width = stat.frameWidth;
      }
      if (typeof stat.frameHeight === "number" && stat.frameHeight > 0) {
        height = stat.frameHeight;
      }

      const bytes = typeof stat.bytesReceived === "number" ? stat.bytesReceived : null;
      const ts = typeof stat.timestamp === "number" ? stat.timestamp : null;
      const pktsRecv = typeof stat.packetsReceived === "number" ? stat.packetsReceived : 0;
      const pktsLost = typeof stat.packetsLost === "number" ? Math.max(0, stat.packetsLost) : 0;

      if (bytes !== null && ts !== null) {
        if (prev && ts > prev.timestampMs && bytes >= prev.bytesReceived) {
          const dtSec = (ts - prev.timestampMs) / 1000;
          if (dtSec > 0) {
            bitrateKbps = Math.round(((bytes - prev.bytesReceived) * 8) / dtSec / 1000);
          }
          const deltaRecv = Math.max(0, pktsRecv - prev.packetsReceived);
          const deltaLost = Math.max(0, pktsLost - prev.packetsLost);
          const deltaTotal = deltaRecv + deltaLost;
          if (deltaTotal > 0) {
            packetLossPct = Math.round((deltaLost / deltaTotal) * 1000) / 10;
          } else {
            packetLossPct = 0;
          }
        } else if (pktsRecv + pktsLost > 0) {
          packetLossPct = Math.round((pktsLost / (pktsRecv + pktsLost)) * 1000) / 10;
        }
        nextSample = {
          bytesReceived: bytes,
          timestampMs: ts,
          packetsReceived: pktsRecv,
          packetsLost: pktsLost,
        };
      }
    } else if (
      type === "candidate-pair" &&
      (stat.state === "succeeded" || stat.nominated === true || stat.selected === true)
    ) {
      if (typeof stat.currentRoundTripTime === "number" && Number.isFinite(stat.currentRoundTripTime)) {
        rttMs = Math.round(stat.currentRoundTripTime * 1000);
      }
    }
  }

  return {
    stats: { bitrateKbps, fps, width, height, rttMs, packetLossPct },
    sample: nextSample,
  };
}

/**
 * Connects a <video> element to MediaMTX using WebRTC (WHEP) first, retrying briefly while
 * the edge stream is waking up, tolerating transient ICE disconnects (~3s grace), polling
 * RTCPeerConnection.getStats(), and automatically falling back to LL-HLS if WebRTC fails.
 */
export function attachStreamPlayer(
  video: HTMLVideoElement,
  opts: AttachStreamPlayerOptions,
): StreamPlayerHandle {
  const whepRetryMax = opts.whepRetryMax ?? 5;
  const whepRetryDelayMs = opts.whepRetryDelayMs ?? 600;
  const whepConnectTimeoutMs = opts.whepConnectTimeoutMs ?? 5000;
  const iceGatherTimeoutMs = opts.iceGatherTimeoutMs ?? 1200;
  const disconnectGraceMs = opts.disconnectGraceMs ?? 3000;
  const statsIntervalMs = opts.statsIntervalMs ?? 1500;

  let stopped = false;
  let currentToken = opts.token;
  let currentHlsUrl = opts.hlsUrl;
  let pc: RTCPeerConnection | null = null;
  let hls: HlsType | null = null;
  let nativeHlsActive = false;
  let nativeHlsRefreshed = false;
  let sessionUrl: string | null = null;
  let fallbackTimer: number | null = null;
  let disconnectTimer: number | null = null;
  let retryTimer: number | null = null;
  let statsTimer: number | null = null;
  let prevStatsSample: RtcStatsSample | undefined;

  const clearTimer = (id: number | null): null => {
    if (id !== null) window.clearTimeout(id);
    return null;
  };

  const stopStatsPolling = () => {
    if (statsTimer !== null) {
      window.clearInterval(statsTimer);
      statsTimer = null;
    }
    prevStatsSample = undefined;
    opts.onStats?.(null);
  };

  const startStatsPolling = (conn: RTCPeerConnection) => {
    stopStatsPolling();
    if (!opts.onStats || typeof conn.getStats !== "function") return;
    const poll = async () => {
      if (stopped || pc !== conn) return;
      try {
        const report = await conn.getStats();
        if (stopped || pc !== conn) return;
        const parsed = parseRtcStats(report as unknown as Iterable<unknown>, prevStatsSample);
        prevStatsSample = parsed.sample;
        opts.onStats?.(parsed.stats);
      } catch {
        // ignore transient getStats errors
      }
    };
    void poll();
    statsTimer = window.setInterval(() => {
      void poll();
    }, statsIntervalMs);
  };

  const cleanupWebRTC = () => {
    fallbackTimer = clearTimer(fallbackTimer);
    disconnectTimer = clearTimer(disconnectTimer);
    retryTimer = clearTimer(retryTimer);
    stopStatsPolling();

    if (pc) {
      pc.ontrack = null;
      pc.onconnectionstatechange = null;
      pc.close();
      pc = null;
    }
    if (sessionUrl) {
      const target = sessionUrl;
      sessionUrl = null;
      fetch(target, {
        method: "DELETE",
        headers: { Authorization: `Bearer ${currentToken}` },
      }).catch(() => {});
    }
  };

  const onNativeHlsError = () => {
    if (stopped || !nativeHlsActive) return;
    if (!nativeHlsRefreshed && currentHlsUrl && video.src !== currentHlsUrl) {
      nativeHlsRefreshed = true;
      video.src = currentHlsUrl;
      video.play().catch(() => {});
    }
  };

  const cleanupHLS = () => {
    if (nativeHlsActive) {
      video.removeEventListener("error", onNativeHlsError);
      nativeHlsActive = false;
      nativeHlsRefreshed = false;
    }
    if (hls) {
      hls.destroy();
      hls = null;
    }
  };

  const startLLHLS = async () => {
    if (stopped) return;
    cleanupWebRTC();
    cleanupHLS();
    opts.onTransport("ll-hls");

    if (video.canPlayType("application/vnd.apple.mpegurl")) {
      nativeHlsActive = true;
      nativeHlsRefreshed = false;
      video.addEventListener("error", onNativeHlsError);
      video.src = currentHlsUrl;
      video.play().catch(() => {});
      return;
    }

    try {
      const { default: Hls } = await import("hls.js");
      if (stopped) return;
      if (!Hls.isSupported()) {
        opts.onTransport("error", "Browser supports neither WebRTC nor HLS");
        return;
      }
      hls = new Hls({
        lowLatencyMode: true,
        liveSyncDurationCount: 2,
        backBufferLength: 10,
        xhrSetup: (xhr) => {
          if (currentToken) {
            xhr.setRequestHeader("Authorization", `Bearer ${currentToken}`);
          }
        },
      });
      hls.loadSource(currentHlsUrl);
      hls.attachMedia(video);
      hls.on(Hls.Events.MANIFEST_PARSED, () => {
        video.play().catch(() => {});
      });
      hls.on(Hls.Events.ERROR, (_ev, data) => {
        if (data.fatal) {
          opts.onTransport("error", `LL-HLS error: ${data.details}`);
        }
      });
    } catch (err) {
      opts.onTransport("error", err instanceof Error ? err.message : "Failed to load LL-HLS player");
    }
  };

  const startWebRTC = async (attempt: number) => {
    if (stopped) return;
    if (typeof RTCPeerConnection === "undefined") {
      void startLLHLS();
      return;
    }

    opts.onTransport("connecting");
    try {
      const conn = new RTCPeerConnection({
        iceServers: [{ urls: "stun:stun.l.google.com:19302" }],
      });
      pc = conn;
      conn.addTransceiver("video", { direction: "recvonly" });

      conn.ontrack = (ev) => {
        if (stopped || pc !== conn) return;
        const stream = ev.streams[0] ?? new MediaStream([ev.track]);
        video.srcObject = stream;
        video.play().catch(() => {});
      };

      conn.onconnectionstatechange = () => {
        if (pc !== conn || stopped) return;
        if (conn.connectionState === "connected") {
          fallbackTimer = clearTimer(fallbackTimer);
          disconnectTimer = clearTimer(disconnectTimer);
          opts.onTransport("webrtc");
          startStatsPolling(conn);
        } else if (conn.connectionState === "disconnected") {
          if (disconnectTimer === null) {
            disconnectTimer = window.setTimeout(() => {
              disconnectTimer = null;
              if (!stopped && pc === conn && conn.connectionState !== "connected") {
                void startLLHLS();
              }
            }, disconnectGraceMs);
          }
        } else if (conn.connectionState === "failed") {
          void startLLHLS();
        }
      };

      const offer = await conn.createOffer();
      await conn.setLocalDescription(offer);

      await waitIceGathering(conn, iceGatherTimeoutMs);
      if (stopped || pc !== conn || !conn.localDescription) return;

      const res = await fetch(opts.whepUrl, {
        method: "POST",
        headers: {
          "Content-Type": "application/sdp",
          Authorization: `Bearer ${currentToken}`,
        },
        body: conn.localDescription.sdp,
      });

      if (!res.ok) {
        const retryableStatus = res.status === 404 || res.status === 502 || res.status === 503 || res.status === 504;
        const waking = opts.getStreamStatus?.() === "starting";
        if (retryableStatus && waking && attempt < whepRetryMax && !stopped) {
          cleanupWebRTC();
          const delay = Math.min(2000, whepRetryDelayMs * (attempt + 1));
          retryTimer = window.setTimeout(() => {
            retryTimer = null;
            void startWebRTC(attempt + 1);
          }, delay);
          return;
        }
        void startLLHLS();
        return;
      }

      sessionUrl = res.headers.get("Location");
      const answerSdp = await res.text();
      if (stopped || pc !== conn) return;

      fallbackTimer = window.setTimeout(() => {
        if (!stopped && pc === conn && conn.connectionState !== "connected") {
          void startLLHLS();
        }
      }, whepConnectTimeoutMs);

      await conn.setRemoteDescription({ type: "answer", sdp: answerSdp });
    } catch {
      if (stopped) return;
      const waking = opts.getStreamStatus?.() === "starting";
      if (waking && attempt < whepRetryMax) {
        cleanupWebRTC();
        const delay = Math.min(2000, whepRetryDelayMs * (attempt + 1));
        retryTimer = window.setTimeout(() => {
          retryTimer = null;
          void startWebRTC(attempt + 1);
        }, delay);
        return;
      }
      void startLLHLS();
    }
  };

  void startWebRTC(0);

  return {
    updateCredentials: ({ token, hlsUrl }) => {
      if (token) {
        currentToken = token;
      }
      if (hlsUrl) {
        currentHlsUrl = hlsUrl;
        nativeHlsRefreshed = false;
      }
    },
    stop: () => {
      stopped = true;
      cleanupWebRTC();
      cleanupHLS();
      video.srcObject = null;
      video.removeAttribute("src");
    },
  };
}

function waitIceGathering(pc: RTCPeerConnection, timeoutMs: number): Promise<void> {
  if (pc.iceGatheringState === "complete") {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    const done = () => {
      pc.removeEventListener("icegatheringstatechange", onState);
      window.clearTimeout(timer);
      resolve();
    };
    const onState = () => {
      if (pc.iceGatheringState === "complete") done();
    };
    const timer = window.setTimeout(done, timeoutMs);
    pc.addEventListener("icegatheringstatechange", onState);
  });
}
