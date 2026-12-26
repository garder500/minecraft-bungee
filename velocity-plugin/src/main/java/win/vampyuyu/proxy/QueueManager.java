package win.vampyuyu.proxy;

import java.time.Duration;
import java.time.Instant;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.function.Supplier;

public final class QueueManager {
  public interface Sink {
    void sendChat(UUID playerId, String message);

    void sendActionBar(UUID playerId, String message);

    void connect(UUID playerId, String serverId);
  }

  public record QueuedPlayer(String serverId, Instant enqueuedAt) {}

  private final Map<UUID, QueuedPlayer> queued = new ConcurrentHashMap<>();
  private final Sink sink;
  private final Supplier<Instant> clock;

  public QueueManager(Sink sink) {
    this(sink, Instant::now);
  }

  public QueueManager(Sink sink, Supplier<Instant> clock) {
    this.sink = sink;
    this.clock = clock;
  }

  public boolean isEmpty() {
    return queued.isEmpty();
  }

  public int size() {
    return queued.size();
  }

  public void enqueue(UUID playerId, String serverId, String powerState, int queuePos) {
    QueuedPlayer prev = queued.get(playerId);
    if (prev != null && prev.serverId().equals(serverId)) {
      sink.sendActionBar(playerId, formatActionBar(serverId, powerState, queuePos, elapsed(prev)));
      return;
    }
    QueuedPlayer entry = new QueuedPlayer(serverId, clock.get());
    queued.put(playerId, entry);
    String name = displayName(serverId);
    if ("queued".equals(powerState) && queuePos > 0) {
      sink.sendChat(
          playerId,
          name + " is queued to start (position #" + queuePos + "). Use /cancel to leave the queue.");
    } else {
      sink.sendChat(
          playerId,
          "Starting " + name + "… You will be transferred automatically. Use /cancel to cancel.");
    }
    sink.sendActionBar(playerId, formatActionBar(serverId, powerState, queuePos, 0));
  }

  public boolean cancel(UUID playerId) {
    QueuedPlayer removed = queued.remove(playerId);
    if (removed == null) {
      return false;
    }
    sink.sendChat(playerId, "Cancelled waiting for " + displayName(removed.serverId()) + ".");
    sink.sendActionBar(playerId, "");
    return true;
  }

  public void remove(UUID playerId) {
    queued.remove(playerId);
  }

  public void onStatusTick(Map<String, ControllerClient.ServerState> states) {
    for (Map.Entry<UUID, QueuedPlayer> entry : queued.entrySet()) {
      UUID playerId = entry.getKey();
      QueuedPlayer qp = entry.getValue();
      ControllerClient.ServerState st = states.get(qp.serverId());
      if (st == null) {
        sink.sendActionBar(
            playerId, formatActionBar(qp.serverId(), "starting", 0, elapsed(qp)));
        continue;
      }
      if (st.isRunning()) {
        if (queued.remove(playerId, qp)) {
          sink.sendChat(playerId, displayName(qp.serverId()) + " is ready! Transferring…");
          sink.sendActionBar(playerId, "");
          sink.connect(playerId, qp.serverId());
        }
        continue;
      }
      if (st.maintenance()) {
        if (queued.remove(playerId, qp)) {
          sink.sendChat(
              playerId,
              displayName(qp.serverId()) + " is in maintenance mode and cannot be started.");
          sink.sendActionBar(playerId, "");
        }
        continue;
      }
      if (st.lastError() != null && !st.lastError().isBlank() && "sleeping".equals(st.powerState())) {
        if (queued.remove(playerId, qp)) {
          sink.sendChat(
              playerId,
              "Failed to start " + displayName(qp.serverId()) + ": " + st.lastError());
          sink.sendActionBar(playerId, "");
        }
        continue;
      }
      sink.sendActionBar(
          playerId,
          formatActionBar(qp.serverId(), st.powerState(), st.queuePosition(), elapsed(qp)));
    }
  }

  private long elapsed(QueuedPlayer qp) {
    return Math.max(0, Duration.between(qp.enqueuedAt(), clock.get()).toSeconds());
  }

  static String formatActionBar(String serverId, String powerState, int queuePos, long elapsedSec) {
    String name = displayName(serverId);
    if ("queued".equals(powerState) && queuePos > 0) {
      return "Starting " + name + " (queued #" + queuePos + ") — " + elapsedSec + "s · /cancel";
    }
    return "Starting " + name + "… " + elapsedSec + "s · /cancel";
  }

  static String displayName(String serverId) {
    if (serverId == null || serverId.isEmpty()) {
      return "";
    }
    return Character.toUpperCase(serverId.charAt(0)) + serverId.substring(1);
  }
}
