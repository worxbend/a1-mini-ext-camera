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
  whepRequestTimeoutMs?: number;
  whepConnectTimeoutMs?: number;
  iceGatherTimeoutMs?: number;
  disconnectGraceMs?: number;
  statsIntervalMs?: number;
}

/**
 * Extracts video bitrate, FPS, resolution, RTT, and packet loss from an RTCStatsReport.
 * Prefers transport.selectedCandidatePairId, then selected/nominated pairs, before falling
 * back to any succeeded candidate pair.
 */
export function parseRtcStats(
  report: Iterable<unknown>,
  prev?: RtcStatsSample,
): { stats: PlayerStats; sample?: RtcStatsSample } {
  let bitrateKbps: number | null = null;
  let fps: number | null = null;
  let width: number | null = null;
  let height: number | null = null;
  let packetLossPct: number | null = null;
  let nextSample: RtcStatsSample | undefined = prev;

  const entries: Array<{ id?: string; stat: Record<string, unknown> }> = [];
  for (const raw of report) {
    // Map/RTCStatsReport iteration yields [id, stat] pairs; plain arrays yield stat objects.
    if (Array.isArray(raw)) {
      const [key, item] = raw;
      if (item && typeof item === "object") {
        const rec = item as Record<string, unknown>;
        entries.push({
          id: typeof key === "string" ? key : typeof rec.id === "string" ? rec.id : undefined,
          stat: rec,
        });
      }
    } else if (raw && typeof raw === "object") {
      const rec = raw as Record<string, unknown>;
      entries.push({
        id: typeof rec.id === "string" ? rec.id : undefined,
        stat: rec,
      });
    }
  }

  let selectedPairId: string | null = null;
  for (const { stat } of entries) {
    if (
      stat.type === "transport" &&
      typeof stat.selectedCandidatePairId === "string" &&
      stat.selectedCandidatePairId !== ""
    ) {
      selectedPairId = stat.selectedCandidatePairId;
      break;
    }
  }

  let transportPairRtt: number | null = null;
  let activePairRtt: number | null = null;
  let succeededPairRtt: number | null = null;

  for (const { id, stat } of entries) {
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
    } else if (type === "candidate-pair") {
      if (typeof stat.currentRoundTripTime !== "number" || !Number.isFinite(stat.currentRoundTripTime)) {
        continue;
      }
      const rtt = Math.round(stat.currentRoundTripTime * 1000);
      const statId = typeof stat.id === "string" ? stat.id : id;
      if (selectedPairId && (id === selectedPairId || statId === selectedPairId)) {
        transportPairRtt = rtt;
      } else if (stat.selected === true || stat.nominated === true) {
        if (activePairRtt === null || stat.selected === true) {
          activePairRtt = rtt;
        }
      } else if (stat.state === "succeeded" && succeededPairRtt === null) {
        succeededPairRtt = rtt;
      }
    }
  }

  const rttMs = transportPairRtt ?? activePairRtt ?? succeededPairRtt;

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
  const whepRequestTimeoutMs = opts.whepRequestTimeoutMs ?? 8000;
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
  let loadedNativeHlsUrl: string | null = null;
  let sessionUrl: string | null = null;
  let whepAbort: AbortController | null = null;
  let whepReqTimer: number | null = null;
  let fallbackTimer: number | null = null;
  let disconnectTimer: number | null = null;
  let retryTimer: number | null = null;
  let statsTimer: number | null = null;
  let prevStatsSample: RtcStatsSample | undefined;

  const clearTimer = (id: number | null): null => {
    if (id !== null) window.clearTimeout(id);
    return null;
  };

  const deleteWhepSession = (target: string) => {
    fetch(target, {
      method: "DELETE",
      headers: { Authorization: `Bearer ${currentToken}` },
    }).catch(() => {});
  };

  const canRetryColdWake = (attempt: number): boolean => {
    if (stopped) return false;
    const status = opts.getStreamStatus?.();
    if (status === "idle" || status === "starting") {
      return attempt < whepRetryMax;
    }
    if (status === "live") {
      return attempt < Math.min(whepRetryMax, 2);
    }
    return false;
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
    whepReqTimer = clearTimer(whepReqTimer);
    if (whepAbort) {
      const ac = whepAbort;
      whepAbort = null;
      ac.abort();
    }
    fallbackTimer = clearTimer(fallbackTimer);
    disconnectTimer = clearTimer(disconnectTimer);
    retryTimer = clearTimer(retryTimer);
    stopStatsPolling();

    video.srcObject = null;
    if (pc) {
      pc.ontrack = null;
      pc.onconnectionstatechange = null;
      pc.close();
      pc = null;
    }
    if (sessionUrl) {
      const target = sessionUrl;
      sessionUrl = null;
      deleteWhepSession(target);
    }
  };

  const onNativeHlsError = () => {
    if (stopped || !nativeHlsActive) return;
    if (!nativeHlsRefreshed && currentHlsUrl && currentHlsUrl !== loadedNativeHlsUrl) {
      nativeHlsRefreshed = true;
      loadedNativeHlsUrl = currentHlsUrl;
      video.src = currentHlsUrl;
      video.play().catch(() => {});
      return;
    }
    opts.onTransport("error", "LL-HLS playback error");
  };

  const cleanupHLS = () => {
    if (nativeHlsActive) {
      video.removeEventListener("error", onNativeHlsError);
      nativeHlsActive = false;
      nativeHlsRefreshed = false;
      loadedNativeHlsUrl = null;
      video.removeAttribute("src");
      if (typeof video.load === "function") {
        video.load();
      }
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
      loadedNativeHlsUrl = currentHlsUrl;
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
    let conn: RTCPeerConnection | null = null;
    let attemptAbort: AbortController | null = null;
    let attemptReqTimer: number | null = null;
    let pendingLocation: string | null = null;

    const clearAttemptRequest = () => {
      if (attemptReqTimer !== null) {
        window.clearTimeout(attemptReqTimer);
        if (whepReqTimer === attemptReqTimer) {
          whepReqTimer = null;
        }
        attemptReqTimer = null;
      }
      if (attemptAbort && whepAbort === attemptAbort) {
        whepAbort = null;
      }
    };

    try {
      const peer = new RTCPeerConnection({
        iceServers: [{ urls: "stun:stun.l.google.com:19302" }],
      });
      conn = peer;
      pc = peer;
      peer.addTransceiver("video", { direction: "recvonly" });

      peer.ontrack = (ev) => {
        if (stopped || pc !== peer) return;
        const stream = ev.streams[0] ?? new MediaStream([ev.track]);
        video.srcObject = stream;
        video.play().catch(() => {});
      };

      peer.onconnectionstatechange = () => {
        if (pc !== peer || stopped) return;
        if (peer.connectionState === "connected") {
          fallbackTimer = clearTimer(fallbackTimer);
          disconnectTimer = clearTimer(disconnectTimer);
          opts.onTransport("webrtc");
          startStatsPolling(peer);
        } else if (peer.connectionState === "disconnected") {
          if (disconnectTimer === null) {
            disconnectTimer = window.setTimeout(() => {
              disconnectTimer = null;
              if (!stopped && pc === peer && peer.connectionState !== "connected") {
                void startLLHLS();
              }
            }, disconnectGraceMs);
          }
        } else if (peer.connectionState === "failed") {
          void startLLHLS();
        }
      };

      const offer = await peer.createOffer();
      await peer.setLocalDescription(offer);

      await waitIceGathering(peer, iceGatherTimeoutMs);
      if (stopped || pc !== peer || !peer.localDescription) return;

      attemptAbort = new AbortController();
      whepAbort = attemptAbort;
      attemptReqTimer = window.setTimeout(() => {
        attemptAbort?.abort();
      }, whepRequestTimeoutMs);
      whepReqTimer = attemptReqTimer;

      const res = await fetch(opts.whepUrl, {
        method: "POST",
        headers: {
          "Content-Type": "application/sdp",
          Authorization: `Bearer ${currentToken}`,
        },
        body: peer.localDescription.sdp,
        signal: attemptAbort.signal,
      });

      const loc = res.ok ? res.headers.get("Location") : null;
      pendingLocation = loc;

      if (stopped || pc !== peer) {
        clearAttemptRequest();
        if (loc) {
          pendingLocation = null;
          deleteWhepSession(loc);
        }
        return;
      }

      if (!res.ok) {
        clearAttemptRequest();
        const retryableStatus = res.status === 404 || res.status === 502 || res.status === 503 || res.status === 504;
        if (retryableStatus && canRetryColdWake(attempt)) {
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

      const answerSdp = await res.text();
      clearAttemptRequest();

      if (stopped || pc !== peer) {
        if (loc) {
          pendingLocation = null;
          deleteWhepSession(loc);
        }
        return;
      }

      sessionUrl = loc;
      pendingLocation = null;

      fallbackTimer = window.setTimeout(() => {
        if (!stopped && pc === peer && peer.connectionState !== "connected") {
          void startLLHLS();
        }
      }, whepConnectTimeoutMs);

      await peer.setRemoteDescription({ type: "answer", sdp: answerSdp });
    } catch {
      clearAttemptRequest();
      if (pendingLocation) {
        const orphan = pendingLocation;
        pendingLocation = null;
        deleteWhepSession(orphan);
      }
      if (stopped || pc !== conn) return;
      if (canRetryColdWake(attempt)) {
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
