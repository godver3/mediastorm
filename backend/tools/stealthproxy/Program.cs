// fpproxy — a tiny compatibility proxy that makes mediastorm's indexer
// requests present the same client profile as Prowlarr (searches) and Radarr
// (NZB grabs). mediastorm talks to it over plaintext localhost; it forwards to
// the real indexer over TLS. Because it runs on the same .NET + OpenSSL runtime
// Prowlarr ships, the outbound TLS handshake (JA3/JA4) and HTTP/2 settings
// match automatically; this code only has to match headers and query shape.
//
// Config via env:
//   FP_LISTEN     e.g. http://+:8191/           (inbound, plaintext)
//   FP_UPSTREAM   e.g. https://indexer.example   (real indexer origin)
//   FP_PROWLARR_UA  default "Prowlarr/3.1.0.5799 (alpine 3.24.4)"
//   FP_RADARR_UA    default "Radarr/7.0.3.10918 (alpine 3.24.4)"
// (mediastorm's managed proxy always passes these via env from config defaults;
//  the literals below are only the standalone fallback. Keep them in step with
//  config.DefaultProwlarrUserAgent / config.DefaultRadarrUserAgent.)
// Per-request override of the upstream origin: header "X-FP-Upstream".

using System.Net;
using System.Net.Http.Headers;
using System.Security.Cryptography;
using System.Text;

string listen = Environment.GetEnvironmentVariable("FP_LISTEN") ?? "http://+:8191/";
string upstream = (Environment.GetEnvironmentVariable("FP_UPSTREAM") ?? "").TrimEnd('/');
string prowlarrUa = Environment.GetEnvironmentVariable("FP_PROWLARR_UA") ?? "Prowlarr/3.1.0.5799 (alpine 3.24.4)";
string radarrUa = Environment.GetEnvironmentVariable("FP_RADARR_UA") ?? "Radarr/7.0.3.10918 (alpine 3.24.4)";
// How mediastorm reaches this proxy. Search/caps responses have upstream
// download links rewritten to this base, so NZB grabs come back through the
// proxy (and get the Radarr profile) instead of hitting the indexer directly.
string publicBase = (Environment.GetEnvironmentVariable("FP_PUBLIC_BASE") ?? "").TrimEnd('/');
// Upstream domains this proxy may forward to (comma-separated); a domain also
// allows its subdomains, since indexers hand out NZB links on other hosts of
// their domain than the API. mediastorm's managed proxy sets it to the opted-in
// indexers, so the proxy is never an open forwarder. Empty (standalone use)
// means no restriction.
var allowedHosts = new HashSet<string>(
    (Environment.GetEnvironmentVariable("FP_ALLOWED_HOSTS") ?? "")
        .Split(',', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries),
    StringComparer.OrdinalIgnoreCase);

// One shared client, HTTP/2 preferred via ALPN (offers h2 + http/1.1, exactly
// like Prowlarr). AutomaticDecompression advertises "gzip, br" and transparently
// decodes the response so mediastorm receives plain bytes.
var handler = new SocketsHttpHandler
{
    // Off, so the handler does not inject its own accept-encoding (it appends it
    // after our headers, in the wrong order). We advertise and decode manually.
    AutomaticDecompression = DecompressionMethods.None,
    PooledConnectionLifetime = TimeSpan.FromMinutes(5),
    EnableMultipleHttp2Connections = false,
    UseCookies = false,
};
var client = new HttpClient(handler) { Timeout = TimeSpan.FromSeconds(60) };

var listener = new HttpListener();
foreach (var p in listen.Split(',', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries))
    listener.Prefixes.Add(p);
listener.Start();
Console.WriteLine($"fpproxy listening on {listen} -> upstream {(upstream == "" ? "(per-request)" : upstream)}");

// Prowlarr's observed Newznab parameter order; anything not listed keeps its
// relative order after these.
string[] order = { "t", "extended", "cat", "apikey", "q", "imdbid", "tmdbid", "tvdbid", "traktid", "imdbtitle", "imdbyear", "season", "ep", "rid", "genre", "album", "artist", "label", "year", "limit", "offset" };

while (true)
{
    HttpListenerContext ctx;
    try { ctx = await listener.GetContextAsync(); }
    catch (Exception e) { Console.WriteLine($"accept error: {e.Message}"); continue; }
    _ = Task.Run(() => Handle(ctx));
}

async Task Handle(HttpListenerContext ctx)
{
    var req = ctx.Request;
    var resp = ctx.Response;
    try
    {
        string origin = req.Headers["X-FP-Upstream"]?.TrimEnd('/')
                        ?? (upstream != "" ? upstream : throw new InvalidOperationException("no upstream"));
        if (!Uri.TryCreate(origin, UriKind.Absolute, out var originUri)
            || (originUri.Scheme != Uri.UriSchemeHttps && originUri.Scheme != Uri.UriSchemeHttp))
            throw new InvalidOperationException("invalid upstream origin");
        if (allowedHosts.Count > 0 && !HostAllowed(originUri.Host))
        {
            Console.WriteLine($"rejected upstream host {originUri.Host} (not an opted-in indexer)");
            resp.StatusCode = 403;
            var deny = Encoding.UTF8.GetBytes("fpproxy: upstream host not allowed");
            resp.ContentLength64 = deny.Length;
            await resp.OutputStream.WriteAsync(deny);
            return;
        }
        origin = originUri.GetLeftPart(UriPartial.Authority);
        string path = req.Url!.AbsolutePath;
        var q = new Query(req.Url!.Query);

        bool isNzb = path.Contains("getnzb", StringComparison.OrdinalIgnoreCase)
                     || string.Equals(q["t"], "get", StringComparison.OrdinalIgnoreCase)
                     || path.Contains("download", StringComparison.OrdinalIgnoreCase);
        string? t = q["t"];
        bool isCaps = string.Equals(t, "caps", StringComparison.OrdinalIgnoreCase);
        bool isSearch = !isNzb && !isCaps;

        string targetUrl;
        if (isNzb)
        {
            // NZB grab: forward the query untouched (Radarr leg).
            targetUrl = origin + path + (req.Url!.Query ?? "");
        }
        else
        {
            if (isSearch)
            {
                if (q["extended"] == null) q["extended"] = "1";
                if (q["limit"] == null) q["limit"] = "100";
                if (q["offset"] == null) q["offset"] = "0";
            }
            targetUrl = origin + path + "?" + q.Build(order);
        }

        using var outReq = new HttpRequestMessage(HttpMethod.Get, targetUrl)
        {
            Version = HttpVersion.Version20,
            VersionPolicy = HttpVersionPolicy.RequestVersionOrLower,
        };
        // Header order matters for JA4H and must match the real tool exactly.
        if (isNzb)
        {
            // Radarr's NZB grab: user-agent, accept-encoding. No accept, no traceparent:
            // automatic grabs (RSS, automatic search) run without an Activity; only
            // grabs clicked in the UI add traceparent (observed on Radarr 7.0.3).
            outReq.Headers.TryAddWithoutValidation("User-Agent", radarrUa);
            outReq.Headers.TryAddWithoutValidation("Accept-Encoding", "gzip, br");
        }
        else
        {
            // Prowlarr search/caps: user-agent, accept, accept-encoding, traceparent.
            outReq.Headers.TryAddWithoutValidation("User-Agent", prowlarrUa);
            outReq.Headers.TryAddWithoutValidation("Accept", "application/rss+xml, text/rss+xml, application/xml, text/xml");
            outReq.Headers.TryAddWithoutValidation("Accept-Encoding", "gzip, br");
            outReq.Headers.TryAddWithoutValidation("traceparent", NewTraceparent());
        }

        using var upResp = await client.SendAsync(outReq, HttpCompletionOption.ResponseHeadersRead);
        byte[] raw = await upResp.Content.ReadAsByteArrayAsync();
        byte[] body = Decompress(raw, upResp.Content.Headers.ContentEncoding);

        var ct = upResp.Content.Headers.ContentType?.ToString();
        // Rewrite indexer download links in RSS/XML so NZB grabs return via the
        // proxy. Covers plain and &amp;-escaped forms of the upstream origin.
        if (!isNzb && publicBase.Length > 0 && body.Length > 0
            && (ct == null || ct.Contains("xml", StringComparison.OrdinalIgnoreCase) || ct.Contains("rss", StringComparison.OrdinalIgnoreCase)))
        {
            string s = Encoding.UTF8.GetString(body);
            s = s.Replace(origin, publicBase, StringComparison.OrdinalIgnoreCase);
            body = Encoding.UTF8.GetBytes(s);
        }

        resp.StatusCode = (int)upResp.StatusCode;
        resp.SendChunked = false;
        if (ct != null) resp.ContentType = ct;
        var cd = upResp.Content.Headers.ContentDisposition?.ToString();
        if (cd != null) resp.AddHeader("Content-Disposition", cd);
        resp.ContentLength64 = body.Length;
        await resp.OutputStream.WriteAsync(body);
        Console.WriteLine($"{(isNzb ? "NZB " : isCaps ? "CAPS" : "SRCH")} {req.HttpMethod} {SafePath(path)} -> {(int)upResp.StatusCode} {upResp.Version} {body.Length}b");
    }
    catch (Exception e)
    {
        Console.WriteLine($"error {SafePath(req.Url?.AbsolutePath ?? "")}: {e.Message.Replace(req.Url?.Query ?? "\0", "")}");
        try { resp.StatusCode = 502; var b = Encoding.UTF8.GetBytes("fpproxy: " + e.Message); resp.ContentLength64 = b.Length; await resp.OutputStream.WriteAsync(b); } catch { }
    }
    finally { try { resp.OutputStream.Close(); } catch { } }
}

// HostAllowed reports whether host is an allowed domain or one of its subdomains
// (file.example.com for example.com; never notexample.com).
bool HostAllowed(string host)
{
    host = host.TrimEnd('.');
    foreach (var domain in allowedHosts)
    {
        if (host.Equals(domain, StringComparison.OrdinalIgnoreCase)
            || host.EndsWith("." + domain, StringComparison.OrdinalIgnoreCase))
            return true;
    }
    return false;
}

// Logged paths drop anything after "&": some indexers (Ninja) carry the API key
// as "&r=..." inside the path. Query strings are never logged.
static string SafePath(string path)
{
    int i = path.IndexOf('&');
    return i < 0 ? path : path[..i];
}

static byte[] Decompress(byte[] data, IEnumerable<string> encodings)
{
    string enc = string.Join(",", encodings).ToLowerInvariant();
    if (data.Length == 0) return data;
    try
    {
        using var src = new MemoryStream(data);
        System.IO.Stream dec = enc.Contains("br") ? new System.IO.Compression.BrotliStream(src, System.IO.Compression.CompressionMode.Decompress)
            : enc.Contains("gzip") ? new System.IO.Compression.GZipStream(src, System.IO.Compression.CompressionMode.Decompress)
            : enc.Contains("deflate") ? new System.IO.Compression.DeflateStream(src, System.IO.Compression.CompressionMode.Decompress)
            : (System.IO.Stream)src;
        if (ReferenceEquals(dec, src)) return data;
        using var outMs = new MemoryStream();
        dec.CopyTo(outMs);
        return outMs.ToArray();
    }
    catch { return data; }
}

static string NewTraceparent()
{
    Span<byte> tid = stackalloc byte[16];
    Span<byte> sid = stackalloc byte[8];
    RandomNumberGenerator.Fill(tid);
    RandomNumberGenerator.Fill(sid);
    return $"00-{Convert.ToHexString(tid).ToLowerInvariant()}-{Convert.ToHexString(sid).ToLowerInvariant()}-00";
}

// Minimal ordered query parser/builder (avoids a System.Web dependency).
sealed class Query
{
    private readonly List<KeyValuePair<string, string>> _items = new();
    public Query(string raw)
    {
        raw = raw.StartsWith('?') ? raw[1..] : raw;
        if (raw.Length == 0) return;
        foreach (var part in raw.Split('&', StringSplitOptions.RemoveEmptyEntries))
        {
            int eq = part.IndexOf('=');
            string k = eq < 0 ? part : part[..eq];
            string v = eq < 0 ? "" : part[(eq + 1)..];
            _items.Add(new(Uri.UnescapeDataString(k.Replace('+', ' ')), Uri.UnescapeDataString(v.Replace('+', ' '))));
        }
    }
    public string? this[string key]
    {
        get => _items.FirstOrDefault(i => string.Equals(i.Key, key, StringComparison.OrdinalIgnoreCase)).Key is null ? null
               : _items.First(i => string.Equals(i.Key, key, StringComparison.OrdinalIgnoreCase)).Value;
        set
        {
            _items.RemoveAll(i => string.Equals(i.Key, key, StringComparison.OrdinalIgnoreCase));
            if (value != null) _items.Add(new(key, value));
        }
    }
    public string Build(string[] order)
    {
        var ordered = _items
            .Select((kv, idx) => (kv, idx))
            .OrderBy(x =>
            {
                int i = Array.IndexOf(order, x.kv.Key.ToLowerInvariant());
                return i < 0 ? 1000 + x.idx : i;
            });
        var sb = new StringBuilder();
        foreach (var (kv, _) in ordered)
        {
            if (sb.Length > 0) sb.Append('&');
            sb.Append(Uri.EscapeDataString(kv.Key)).Append('=').Append(Uri.EscapeDataString(kv.Value));
        }
        return sb.ToString();
    }
}
