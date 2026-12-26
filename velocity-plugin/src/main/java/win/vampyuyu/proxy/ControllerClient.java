package win.vampyuyu.proxy;

import com.google.gson.Gson;
import com.google.gson.JsonElement;
import com.google.gson.JsonObject;
import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.HashMap;
import java.util.Map;

public final class ControllerClient {
  private static final Gson GSON = new Gson();
  private final String baseUrl;
  private final String token;
  private final HttpClient http;

  public record ServerState(
      String powerState,
      int queuePosition,
      int elapsedSeconds,
      int idleSeconds,
      boolean maintenance,
      String lastError) {
    public boolean isRunning() {
      return "running".equals(powerState);
    }
  }

  public record StatusSnapshot(int idleMinutes, Map<String, ServerState> servers) {}

  public record WakeResult(int statusCode, String powerState, int queuePosition, String error) {
    public boolean isReady() {
      return statusCode == 200 && "running".equals(powerState);
    }

    public boolean isQueuedOrStarting() {
      return statusCode == 202;
    }

    public boolean isBlocked() {
      return statusCode == 409;
    }
  }

  public ControllerClient(String baseUrl, String token) {
    this.baseUrl = baseUrl.endsWith("/") ? baseUrl.substring(0, baseUrl.length() - 1) : baseUrl;
    this.token = token;
    this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(3)).build();
  }

  public static ControllerClient fromEnv() throws IOException {
    String url = System.getenv("CONTROLLER_URL");
    if (url == null || url.isBlank()) {
      url = "http://controller:8081";
    }
    String tokenFile = System.getenv("ROLE_BRIDGE_TOKEN_FILE");
    if (tokenFile == null || tokenFile.isBlank()) {
      tokenFile = "/run/secrets/role_bridge_token";
    }
    String token = Files.readString(Path.of(tokenFile)).trim();
    return new ControllerClient(url, token);
  }

  public StatusSnapshot fetchStatus() throws IOException, InterruptedException {
    HttpRequest req =
        HttpRequest.newBuilder()
            .uri(URI.create(baseUrl + "/ondemand/status"))
            .timeout(Duration.ofSeconds(4))
            .header("Authorization", "Bearer " + token)
            .GET()
            .build();
    HttpResponse<String> resp = http.send(req, HttpResponse.BodyHandlers.ofString());
    if (resp.statusCode() != 200) {
      throw new IOException("Controller returned HTTP " + resp.statusCode());
    }
    JsonObject root = GSON.fromJson(resp.body(), JsonObject.class);
    int idleMinutes = root.has("idleMinutes") ? root.get("idleMinutes").getAsInt() : 10;
    Map<String, ServerState> servers = new HashMap<>();
    if (root.has("servers") && root.get("servers").isJsonObject()) {
      JsonObject map = root.getAsJsonObject("servers");
      for (Map.Entry<String, JsonElement> entry : map.entrySet()) {
        JsonObject obj = entry.getValue().getAsJsonObject();
        servers.put(
            entry.getKey(),
            new ServerState(
                str(obj, "powerState", "sleeping"),
                num(obj, "queuePosition", 0),
                num(obj, "elapsedSeconds", 0),
                num(obj, "idleSeconds", 0),
                bool(obj, "maintenance", false),
                str(obj, "lastError", "")));
      }
    }
    return new StatusSnapshot(idleMinutes, servers);
  }

  public WakeResult wake(String serverId) throws IOException, InterruptedException {
    HttpRequest req =
        HttpRequest.newBuilder()
            .uri(URI.create(baseUrl + "/ondemand/" + serverId + "/wake"))
            .timeout(Duration.ofSeconds(5))
            .header("Authorization", "Bearer " + token)
            .POST(HttpRequest.BodyPublishers.noBody())
            .build();
    HttpResponse<String> resp = http.send(req, HttpResponse.BodyHandlers.ofString());
    JsonObject obj = GSON.fromJson(resp.body(), JsonObject.class);
    String state =
        obj != null
            ? str(obj, "powerState", str(obj, "state", ""))
            : "";
    int pos = obj != null ? num(obj, "queuePosition", 0) : 0;
    String err = obj != null ? str(obj, "error", "") : "";
    return new WakeResult(resp.statusCode(), state, pos, err);
  }

  private static String str(JsonObject o, String k, String def) {
    return o.has(k) && !o.get(k).isJsonNull() ? o.get(k).getAsString() : def;
  }

  private static int num(JsonObject o, String k, int def) {
    return o.has(k) && !o.get(k).isJsonNull() ? o.get(k).getAsInt() : def;
  }

  private static boolean bool(JsonObject o, String k, boolean def) {
    return o.has(k) && !o.get(k).isJsonNull() ? o.get(k).getAsBoolean() : def;
  }
}
