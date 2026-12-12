// Uses the connection pools of the drivers, which reset connections between uses.
using System.Data.Common;
using System.Net;
using System.Text;
using System.Text.Json;

Func<string, string?> env = Environment.GetEnvironmentVariable;
var isFixed = env("DEMO_MODE") == "fixed";
DbDataSource db = env("PG_PORT") is { } pg
    ? Npgsql.NpgsqlDataSource.Create($"Host=127.0.0.1;Port={pg};Username=demo;Password=secret;Database=postgres")
    : new MySqlConnector.MySqlDataSource($"Server=127.0.0.1;Port={env("DB_PORT")};User ID=root;Password={env("DB_PASSWORD")};Database=demo;AllowPublicKeyRetrieval=true");
var http = new HttpClient();

DbCommand Command(DbConnection c, string sql, params object[] values)
{
    var q = c.CreateCommand();
    q.CommandText = sql;
    for (var i = 0; i < values.Length; i++)
    {
        var p = q.CreateParameter();
        (p.ParameterName, p.Value) = ("p" + i, values[i]);
        q.Parameters.Add(p);
    }
    return q;
}

string Order(int id)
{
    using var c = db.OpenConnection();
    string? name;
    string note;
    using (var q = Command(c, "SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = @p0 AND o.created_at < @p1", id, DateTime.UtcNow))
    {
        q.Prepare();
        using var r = q.ExecuteReader();
        r.Read();
        (note, name) = (r.GetString(0), r.IsDBNull(1) ? null : r.GetString(1));
    }
    var who = (isFixed ? name ?? "deleted" : name!).ToUpperInvariant();
    using var tx = c.BeginTransaction();
    using var w = Command(c, "INSERT INTO views (order_id, who) VALUES (@p0, @p1)", id, who);
    w.Transaction = tx;
    w.ExecuteNonQuery();
    tx.Commit();
    return who + " " + note;
}

string Pay()
{
    var res = http.PostAsync(env("API_URL") + "/charge", new StringContent("{\"amount\":5}", Encoding.UTF8, "application/json")).Result;
    var charge = JsonDocument.Parse(res.Content.ReadAsStringAsync().Result).RootElement.GetProperty("charge");
    if (isFixed && charge.ValueKind == JsonValueKind.Null) return "declined";
    return charge.GetProperty("id").GetString()!;
}

var server = new HttpListener();
server.Prefixes.Add($"http://127.0.0.1:{env("APP_PORT")}/");
server.Start();
while (true)
{
    var x = server.GetContext();
    string body;
    try
    {
        body = x.Request.Url!.AbsolutePath == "/pay" ? Pay() : Order(int.Parse(x.Request.QueryString["id"]!));
    }
    catch (Exception e)
    {
        Console.Error.WriteLine(e);
        (x.Response.StatusCode, body) = (500, "error");
    }
    x.Response.Close(Encoding.UTF8.GetBytes(body), true);
}
