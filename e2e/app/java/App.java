import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import java.net.InetSocketAddress;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.DriverManager;
import java.sql.SQLException;
import java.sql.Timestamp;

/** Keeps a single database connection open between requests. */
public class App {
    static final boolean fixed = "fixed".equals(System.getenv("DEMO_MODE"));
    static Connection db;

    public static void main(String[] args) throws Exception {
        db = connect();
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", Integer.parseInt(System.getenv("APP_PORT"))), 0);
        server.createContext("/", App::handle);
        server.start();
    }

    static Connection connect() throws SQLException {
        String pg = System.getenv("PG_PORT");
        if (pg != null) return DriverManager.getConnection("jdbc:postgresql://127.0.0.1:" + pg + "/postgres", "demo", "secret");
        String password = System.getenv("DB_PASSWORD");
        return DriverManager.getConnection("jdbc:mysql://127.0.0.1:" + System.getenv("DB_PORT") + "/demo?allowPublicKeyRetrieval=true",
            "root", password == null ? "" : password);
    }

    static void handle(HttpExchange x) throws java.io.IOException {
        int status = 200;
        byte[] body;
        try {
            String query = x.getRequestURI().getQuery();
            String result = x.getRequestURI().getPath().equals("/pay") ? pay() : order(Integer.parseInt(query.replaceAll("^id=|&.*", "")));
            body = result.getBytes(StandardCharsets.UTF_8);
        } catch (Exception e) {
            System.err.println(e);
            status = 500;
            body = "error".getBytes();
        }
        x.sendResponseHeaders(status, body.length);
        x.getResponseBody().write(body);
        x.close();
    }

    static String order(int id) throws SQLException {
        String name, note;
        try (var q = db.prepareStatement("SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ? AND o.created_at < ?")) {
            q.setInt(1, id);
            q.setTimestamp(2, new Timestamp(System.currentTimeMillis()));
            var row = q.executeQuery();
            row.next();
            note = row.getString(1);
            name = row.getString(2);
        }
        String who = (fixed && name == null ? "deleted" : name).toUpperCase();
        db.setAutoCommit(false);
        try (var q = db.prepareStatement("INSERT INTO views (order_id, who) VALUES (?, ?)")) {
            q.setInt(1, id);
            q.setString(2, who);
            q.executeUpdate();
        }
        db.commit();
        db.setAutoCommit(true);
        return who + " " + note;
    }

    static String pay() throws Exception {
        var request = HttpRequest.newBuilder(URI.create(System.getenv("API_URL") + "/charge"))
            .header("Content-Type", "application/json").POST(HttpRequest.BodyPublishers.ofString("{\"amount\":5}")).build();
        String answer = HttpClient.newHttpClient().send(request, HttpResponse.BodyHandlers.ofString()).body();
        if (!answer.startsWith("{\"charge\":")) throw new IllegalStateException(answer);
        if (answer.contains("null") && !fixed) throw new NullPointerException("charge");
        return "declined";
    }
}
