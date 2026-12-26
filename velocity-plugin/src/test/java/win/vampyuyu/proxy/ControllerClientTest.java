package win.vampyuyu.proxy;

import static org.junit.jupiter.api.Assertions.*;

import com.sun.net.httpserver.HttpServer;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import org.junit.jupiter.api.Test;

class ControllerClientTest {
  @Test
  void parsesStatusAndWakeResponses() throws Exception {
    HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
    server.createContext(
        "/ondemand/status",
        ex -> {
          assertEquals("Bearer test-token", ex.getRequestHeaders().getFirst("Authorization"));
          byte[] body =
              """
              {"idleMinutes":10,"servers":{"creative":{"powerState":"sleeping","queuePosition":0,"elapsedSeconds":0,"idleSeconds":0,"maintenance":false}}}
              """
                  .getBytes(StandardCharsets.UTF_8);
          ex.sendResponseHeaders(200, body.length);
          try (OutputStream os = ex.getResponseBody()) {
            os.write(body);
          }
        });
    server.createContext(
        "/ondemand/creative/wake",
        ex -> {
          byte[] body =
              """
              {"powerState":"queued","queuePosition":2}
              """
                  .getBytes(StandardCharsets.UTF_8);
          ex.sendResponseHeaders(202, body.length);
          try (OutputStream os = ex.getResponseBody()) {
            os.write(body);
          }
        });
    server.start();
    try {
      String base = "http://127.0.0.1:" + server.getAddress().getPort();
      ControllerClient client = new ControllerClient(base, "test-token");
      ControllerClient.StatusSnapshot snap = client.fetchStatus();
      assertEquals(10, snap.idleMinutes());
      assertEquals("sleeping", snap.servers().get("creative").powerState());

      ControllerClient.WakeResult wake = client.wake("creative");
      assertTrue(wake.isQueuedOrStarting());
      assertEquals(2, wake.queuePosition());
    } finally {
      server.stop(0);
    }
  }
}
