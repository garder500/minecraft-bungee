package win.vampyuyu.proxy;

import static org.junit.jupiter.api.Assertions.*;

import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.Test;

class QueueManagerTest {
  private static final class RecordingSink implements QueueManager.Sink {
    final List<String> chats = new ArrayList<>();
    final List<String> actionBars = new ArrayList<>();
    final List<String> connects = new ArrayList<>();

    @Override
    public void sendChat(UUID playerId, String message) {
      chats.add(message);
    }

    @Override
    public void sendActionBar(UUID playerId, String message) {
      actionBars.add(message);
    }

    @Override
    public void connect(UUID playerId, String serverId) {
      connects.add(serverId);
    }
  }

  @Test
  void deduplicatesAndTransfersWhenReady() {
    RecordingSink sink = new RecordingSink();
    AtomicReference<Instant> now = new AtomicReference<>(Instant.parse("2026-12-27T10:00:00Z"));
    QueueManager qm = new QueueManager(sink, now::get);
    UUID p1 = UUID.randomUUID();

    qm.enqueue(p1, "creative", "starting", 0);
    qm.enqueue(p1, "creative", "starting", 0);
    assertEquals(1, sink.chats.size());
    assertEquals(1, qm.size());

    now.set(now.get().plusSeconds(15));
    qm.onStatusTick(
        Map.of(
            "creative",
            new ControllerClient.ServerState("running", 0, 15, 600, false, "")));
    assertTrue(qm.isEmpty());
    assertEquals(List.of("creative"), sink.connects);
  }

  @Test
  void cancelAndSwitchTarget() {
    RecordingSink sink = new RecordingSink();
    QueueManager qm = new QueueManager(sink);
    UUID p1 = UUID.randomUUID();

    qm.enqueue(p1, "creative", "queued", 1);
    qm.enqueue(p1, "survival", "queued", 2);
    assertEquals(2, sink.chats.size());
    assertTrue(qm.cancel(p1));
    assertFalse(qm.cancel(p1));
    assertTrue(qm.isEmpty());
  }

  @Test
  void evictsOnMaintenance() {
    RecordingSink sink = new RecordingSink();
    QueueManager qm = new QueueManager(sink);
    UUID p1 = UUID.randomUUID();

    qm.enqueue(p1, "survival", "starting", 0);
    qm.onStatusTick(
        Map.of(
            "survival",
            new ControllerClient.ServerState("maintenance", 0, 0, 0, true, "")));
    assertTrue(qm.isEmpty());
    assertTrue(sink.connects.isEmpty());
    assertTrue(sink.chats.getLast().contains("maintenance"));
  }
}
