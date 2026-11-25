using System.Runtime.InteropServices;

var builder = WebApplication.CreateBuilder(args);
builder.WebHost.UseUrls("http://0.0.0.0:8200");

var app = builder.Build();
app.MapGet("/livez", () => "ok");
app.MapGet("/readyz", () => DatabaseName() is null ? "unavailable" : "ok");
app.MapGet("/version", () => "enrollment-api@dev");

var registration = PosixSignalRegistration.Create(PosixSignal.SIGTERM, context =>
{
    Environment.SetEnvironmentVariable("APP_DRAINING", "1");
    context.Cancel = true;
});

app.Run();

static string? DatabaseName() =>
    Environment.GetEnvironmentVariable("ENROLLMENT_DATABASE") is { Length: > 0 } name ? name : null;
