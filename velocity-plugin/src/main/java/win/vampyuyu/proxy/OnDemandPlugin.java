package win.vampyuyu.proxy;

import com.google.inject.Inject;
import com.velocitypowered.api.command.SimpleCommand;
import com.velocitypowered.api.event.Subscribe;
import com.velocitypowered.api.event.connection.DisconnectEvent;
import com.velocitypowered.api.event.player.ServerPreConnectEvent;
import com.velocitypowered.api.event.proxy.ProxyInitializeEvent;
import com.velocitypowered.api.plugin.Plugin;
import com.velocitypowered.api.proxy.Player;
import com.velocitypowered.api.proxy.ProxyServer;
import com.velocitypowered.api.proxy.server.RegisteredServer;
import java.time.Duration;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicLong;
import net.kyori.adventure.text.Component;
import net.kyori.adventure.text.format.NamedTextColor;
import org.slf4j.Logger;

@Plugin(
    id = "vampyuyu-ondemand",
    name = "Vampyuyu OnDemand",
    version = "0.1.0",
    description = "Starts and queues on-demand Paper servers via controller")
public final class OnDemandPlugin {
  private static final Set<String> DEFAULT_MANAGED = Set.of("creative", "survival");

  private final ProxyServer proxy;
  private final Logger logger;
  private ControllerClient client;
  private QueueManager queue;
  private final Map<String, ControllerClient.ServerState> cachedStates = new ConcurrentHashMap<>();
  private final AtomicLong lastPollMs = new AtomicLong(0);

  @Inject
  public OnDemandPlugin(ProxyServer proxy, Logger logger) {
    this.proxy = proxy;
    this.logger = logger;
  }

  @Subscribe
  public void onProxyInitialize(ProxyInitializeEvent event) {
    try {
      this.client = ControllerClient.fromEnv();
    } catch (Exception e) {
      logger.error("Failed to initialize ControllerClient; on-demand wake disabled", e);
      return;
    }

    this.queue =
        new QueueManager(
            new QueueManager.Sink() {
              @Override
              public void sendChat(UUID playerId, String message) {
                proxy
                    .getPlayer(playerId)
                    .ifPresent(
                        p -> p.sendMessage(Component.text("[Vampyuyu] ", NamedTextColor.GOLD)
                            .append(Component.text(message, NamedTextColor.GRAY))));
              }

              @Override
              public void sendActionBar(UUID playerId, String message) {
                proxy
                    .getPlayer(playerId)
                    .ifPresent(
                        p -> p.sendActionBar(
                            message.isEmpty()
                                ? Component.empty()
                                : Component.text(message, NamedTextColor.YELLOW)));
              }

              @Override
              public void connect(UUID playerId, String serverId) {
                Optional<Player> player = proxy.getPlayer(playerId);
                Optional<RegisteredServer> target = proxy.getServer(serverId);
                if (player.isPresent() && target.isPresent()) {
                  player.get().createConnectionRequest(target.get()).fireAndForget();
                }
              }
            });

    proxy
        .getCommandManager()
        .register(
            proxy.getCommandManager().metaBuilder("cancel").build(),
            (SimpleCommand)
                invocation -> {
                  if (invocation.source() instanceof Player player) {
                    if (!queue.cancel(player.getUniqueId())) {
                      player.sendMessage(
                          Component.text("You are not waiting in any server queue.", NamedTextColor.GRAY));
                    }
                  }
                });

    proxy
        .getScheduler()
        .buildTask(this, this::tick)
        .repeat(Duration.ofSeconds(1))
        .schedule();
  }

  private void tick() {
    if (client == null || queue == null) {
      return;
    }
    long now = System.currentTimeMillis();
    long intervalMs = queue.isEmpty() ? 10_000L : 2_000L;
    if (now - lastPollMs.get() >= intervalMs) {
      lastPollMs.set(now);
      proxy
          .getScheduler()
          .buildTask(
              this,
              () -> {
                try {
                  ControllerClient.StatusSnapshot snap = client.fetchStatus();
                  cachedStates.clear();
                  cachedStates.putAll(snap.servers());
                  if (!queue.isEmpty()) {
                    queue.onStatusTick(cachedStates);
                  }
                } catch (Exception e) {
                  logger.debug("Controller status poll failed: {}", e.getMessage());
                }
              })
          .schedule();
    } else if (!queue.isEmpty()) {
      queue.onStatusTick(cachedStates);
    }
  }

  @Subscribe
  public void onServerPreConnect(ServerPreConnectEvent event) {
    if (client == null || queue == null) {
      return;
    }
    RegisteredServer target = event.getOriginalServer();
    String targetId = target.getServerInfo().getName();
    if (!isManaged(targetId)) {
      return;
    }
    ControllerClient.ServerState cached = cachedStates.get(targetId);
    if (cached != null && cached.isRunning()) {
      return;
    }

    Player player = event.getPlayer();
    event.setResult(ServerPreConnectEvent.ServerResult.denied());
    UUID playerId = player.getUniqueId();

    proxy
        .getScheduler()
        .buildTask(
            this,
            () -> {
              try {
                ControllerClient.WakeResult res = client.wake(targetId);
                if (res.isReady()) {
                  proxy
                      .getPlayer(playerId)
                      .flatMap(p -> proxy.getServer(targetId).map(s -> Map.entry(p, s)))
                      .ifPresent(e -> e.getKey().createConnectionRequest(e.getValue()).fireAndForget());
                } else if (res.isQueuedOrStarting()) {
                  queue.enqueue(playerId, targetId, res.powerState(), res.queuePosition());
                } else if (res.isBlocked()) {
                  String msg =
                      res.error().isBlank()
                          ? QueueManager.displayName(targetId) + " is currently unavailable."
                          : QueueManager.displayName(targetId) + " is unavailable: " + res.error();
                  proxy
                      .getPlayer(playerId)
                      .ifPresent(p -> p.sendMessage(Component.text(msg, NamedTextColor.RED)));
                }
              } catch (Exception e) {
                logger.warn("Wake request for {} failed: {}", targetId, e.getMessage());
                proxy
                    .getPlayer(playerId)
                    .ifPresent(
                        p -> p.sendMessage(
                            Component.text(
                                "Could not reach server controller. Please try again.",
                                NamedTextColor.RED)));
              }
            })
        .schedule();
  }

  @Subscribe
  public void onDisconnect(DisconnectEvent event) {
    if (queue != null) {
      queue.remove(event.getPlayer().getUniqueId());
    }
  }

  private boolean isManaged(String serverId) {
    if (!cachedStates.isEmpty()) {
      return cachedStates.containsKey(serverId);
    }
    return DEFAULT_MANAGED.contains(serverId);
  }
}
