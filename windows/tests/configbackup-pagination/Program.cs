// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Net;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;
using System.Text;
using System.Text.Json.Nodes;
using FalconPulsar.Tray;

// Standalone regression checks, with no external test dependencies or live HTTP.
// Run: dotnet run --project windows/tests/configbackup-pagination
internal static class Program
{
    private static int passed;

    private static async Task<int> Main()
    {
        string isolatedHome = Path.Combine(Path.GetTempPath(), "fp-pagination-" + Guid.NewGuid().ToString("N"));
        string previousHome = ConfigBackup.FalconPulsarHomeDir;
        Directory.CreateDirectory(isolatedHome);
        ConfigBackup.FalconPulsarHomeDir = isolatedHome;
        try
        {
            await SeriesImportResults();
            TargetPathsOnImport(isolatedHome);
            UsersCreatedWithoutTheBundle();
            await Success("default offset advances by item count",
                ["{\"series\":[{\"id\":1},{\"id\":2}],\"has_more\":true}",
                 "{\"series\":[{\"id\":3}],\"has_more\":true}",
                 "{\"series\":[{\"id\":4}],\"has_more\":false}"],
                [0, 2, 3], [1, 2, 3, 4]);
            await Success("explicit offset and existing query",
                ["{\"series\":[{\"id\":1}],\"has_more\":true,\"next_offset\":9}",
                 "{\"items\":[{\"id\":2}]}"],
                [0, 9], [1, 2], path: "/api/v1/series?asset_id=7");
            await Success("hyphenated section alias",
                ["{\"asset-types\":[{\"id\":1}]}"], [0], [1], section: "asset_types");
            await Success("legacy bare array", ["[{\"id\":1}]"], [0], [1]);
            await Success("empty terminal page",
                ["{\"series\":[{\"id\":1}],\"has_more\":true}", "{\"series\":[]}"],
                [0, 1], [1]);
            await Success("empty section", ["{\"series\":[]}"], [0], []);

            await Failure<ConfigBackup.BackupException>("later HTTP failure",
                _ => Task.FromResult(new HttpResponseMessage(HttpStatusCode.ServiceUnavailable)));
            await Failure<ConfigBackup.BackupException>("later HTTP redirect",
                _ => Task.FromResult(new HttpResponseMessage(HttpStatusCode.Found)));
            await Failure<HttpRequestException>("later transport failure",
                _ => throw new HttpRequestException("synthetic disconnected page"));

            var malformedPages = new (string Name, string Json)[]
            {
                ("malformed JSON", "{"),
                ("error-shaped success response", "{\"error\":\"unavailable\"}"),
                ("missing array", "{\"has_more\":false}"),
                ("null array", "{\"series\":null}"),
                ("object array", "{\"series\":{}}"),
                ("string array", "{\"series\":\"bad\"}"),
                ("invalid primary array cannot fall back to items", "{\"series\":null,\"items\":[]}"),
                ("null root", "null"),
                ("scalar root", "42"),
                ("string root", "\"bad\""),
                ("empty continuation", "{\"series\":[],\"has_more\":true,\"next_offset\":2}"),
                ("stalled continuation", "{\"series\":[{}],\"has_more\":true,\"next_offset\":1}"),
                ("backwards continuation", "{\"series\":[{}],\"has_more\":true,\"next_offset\":0}")
            };
            foreach (var page in malformedPages)
                await Failure<ConfigBackup.BackupException>(page.Name, _ => Reply(page.Json));
            foreach (string invalidFlag in new[] { "null", "\"true\"", "1", "0", "[]", "{}" })
                await Failure<ConfigBackup.BackupException>($"invalid has_more {invalidFlag}",
                    _ => Reply($"{{\"series\":[],\"has_more\":{invalidFlag}}}"));
            foreach (string invalidOffset in new[] { "null", "\"2\"", "true", "-1", "1.5", "2.0", "2e0", "2147483648", "[]", "{}" })
                await Failure<ConfigBackup.BackupException>($"invalid next_offset {invalidOffset}",
                    _ => Reply($"{{\"series\":[],\"next_offset\":{invalidOffset}}}"));

            await Failure<ConfigBackup.BackupException>("page cap exhaustion",
                _ => Reply("{\"series\":[{}],\"has_more\":true}"), maxIterations: 2);

            Console.WriteLine($"PASS: {passed} config backup pagination checks (fake HTTP only).");
            return 0;
        }
        catch (Exception exception)
        {
            Console.Error.WriteLine($"FAIL after {passed} checks: {exception}");
            return 1;
        }
        finally
        {
            ConfigBackup.FalconPulsarHomeDir = previousHome;
            Directory.Delete(isolatedHome, recursive: true);
        }
    }

    private static async Task Success(string name, string[] pages, int[] offsets, int[] ids,
        string section = "series", string path = "/api/v1/series")
    {
        using var handler = new FakeHandler(index => Reply(pages[index]));
        using var http = new HttpClient(handler);
        byte[] result = await ConfigBackup.HarvestPaginatedAsync(http, path, section);
        var output = JsonNode.Parse(result).AsObject();
        var actualIds = output[section].AsArray().Select(item => item["id"].GetValue<int>()).ToArray();
        Require(actualIds.SequenceEqual(ids), name + ": lost, repeated, or reordered items");
        Require(output["count"].GetValue<int>() == ids.Length, name + ": incorrect total count");
        Require(handler.Requests.Count == offsets.Length, name + ": unexpected page count");
        string separator = path.Contains('?') ? "&" : "?";
        for (int i = 0; i < offsets.Length; i++)
            Require(handler.Requests[i].PathAndQuery == $"{path}{separator}limit=1000&offset={offsets[i]}",
                name + ": wrong pagination query at page " + i);
        passed++;
    }

    // An import keeps the paths of the machine it runs on, written or not: a
    // target .env that omits a data directory must not adopt the backup's.
    private static void TargetPathsOnImport(string dir)
    {
        string envPath = Path.Combine(dir, "target.env");

        File.WriteAllText(envPath, "FP_ADMIN_USER=admin\nFP_UID=1000\n");
        var kept = ConfigBackup.PreservedEnvForImport(envPath, "/home/operator/falconpulsar");
        var expected = new (string Key, string Value)[] {
            ("FP_HOME", "/home/operator/falconpulsar"),
            ("FP_DATA_DIR", "/home/operator/falconpulsar/data"),
            ("FP_GATEWAY_DATA_DIR", "/home/operator/falconpulsar/ai-gateway-data"),
            ("FP_ENGINE_DATA_DIR", "/home/operator/falconpulsar/ai-engine-data"),
            ("FP_COPILOT_DATA_DIR", "/home/operator/falconpulsar/copilot-data"),
            ("FP_GATEWAY_CONFIG", "/home/operator/falconpulsar/gateway.yaml"),
            ("FP_UID", "1000"),
        };
        foreach (var (key, value) in expected)
        {
            Require(kept.TryGetValue(key, out var got) && got == value,
                $"import: the target's {key} is not kept when its .env omits it (got '{got}')");
            passed++;
        }
        Require(!kept.ContainsKey("FP_ADMIN_USER"), "import: a portable key was kept from the target");
        passed++;

        // What the target wrote wins, and the unwritten ones follow its data directory.
        File.WriteAllText(envPath,
            "FP_DATA_DIR=/srv/stack/data\nFP_GATEWAY_DATA_DIR=/mnt/models/gateway\nFP_ENGINE_DATA_DIR=\n");
        kept = ConfigBackup.PreservedEnvForImport(envPath, "/home/operator/falconpulsar");
        Require(kept["FP_DATA_DIR"] == "/srv/stack/data", "import: a written FP_DATA_DIR was replaced");
        Require(kept["FP_GATEWAY_DATA_DIR"] == "/mnt/models/gateway", "import: a written FP_GATEWAY_DATA_DIR was replaced");
        Require(kept["FP_ENGINE_DATA_DIR"] == "/srv/stack/ai-engine-data", "import: an empty FP_ENGINE_DATA_DIR did not take the target's default");
        Require(kept["FP_COPILOT_DATA_DIR"] == "/srv/stack/copilot-data", "import: FP_COPILOT_DATA_DIR does not follow the target's data directory");
        passed += 4;

        // With no install directory inside the distro there is no default to
        // give: only what the .env writes is kept, as before.
        kept = ConfigBackup.PreservedEnvForImport(envPath, "");
        Require(!kept.ContainsKey("FP_HOME") && !kept.ContainsKey("FP_COPILOT_DATA_DIR"),
            "import: defaults were invented without an install directory");
        passed++;
        File.Delete(envPath);
    }

    // Users created one by one, when the backup's complete bundle is missing
    // or refused. Core refuses an account with no password or one shorter than
    // eight characters, and answers an account that exists with 400.
    private static void UsersCreatedWithoutTheBundle()
    {
        var first = ConfigBackup.UserForCreate(JsonNode.Parse("{\"username\":\"operator-one\",\"email\":\"one@example.com\"}").AsObject());
        var second = ConfigBackup.UserForCreate(JsonNode.Parse("{\"username\":\"operator-two\"}").AsObject());
        string one = first["password"].GetValue<string>(), two = second["password"].GetValue<string>();
        Require(one.Length >= 24 && two.Length >= 24, "users: the password made is not a long random one");
        Require(one != two, "users: two accounts were given the same password");
        Require(first["must_change_password"].GetValue<bool>(), "users: not marked to change the password");
        Require(first["username"].GetValue<string>() == "operator-one" && first["email"].GetValue<string>() == "one@example.com",
            "users: the entry's own fields were lost");
        passed += 4;

        Require(ConfigBackup.UserCreateOutcomeOf(201, "{}") == ConfigBackup.UserCreateOutcome.Created, "users: 201 is not created");
        Require(ConfigBackup.UserCreateOutcomeOf(400, "{\"error\":\"Username already exists\"}") == ConfigBackup.UserCreateOutcome.AlreadyThere,
            "users: an account that is there was counted as a failure");
        Require(ConfigBackup.UserCreateOutcomeOf(409, "") == ConfigBackup.UserCreateOutcome.AlreadyThere, "users: 409 is not already there");
        Require(ConfigBackup.UserCreateOutcomeOf(400, "{\"error\":\"Password must be at least 8 characters\"}") == ConfigBackup.UserCreateOutcome.Refused,
            "users: a refusal was not counted");
        passed += 4;
    }

    private static async Task SeriesImportResults()
    {
        var cases = new (string Json, int Errors)[] {
            ("{\"results\":[{\"status\":\"created\"},{\"status\":\"exists\"}]}", 0),
            ("{\"results\":[{\"status\":\"created\"},{\"status\":\"error\",\"error\":\"storage type conflict\"}]}", 1),
            ("{\"results\":[{\"status\":\"updated\"},{\"status\":\"exists\"}]}", 1),
            ("{\"results\":[{\"status\":\"created\"}]}", 2),
            ("{\"results\":null}", 2), ("{}", 2), ("{", 2),
            ("{\"results\":[{\"status\":1},{\"status\":\"exists\"}]}", 2),
        };
        foreach (var (json, errors) in cases)
        {
            Require(ConfigBackup.CountSeriesImportErrors(Encoding.UTF8.GetBytes(json), 2) == errors, "bulk result: " + json);
            passed++;
        }
        using var handler = new FakeHandler(_ => Reply(cases[1].Json));
        using var http = new HttpClient(handler);
        ConfigBackup.LastImportErrorCount = 0;
        await ConfigBackup.PostSeriesBatchAsync(http, "https://test.invalid", new JsonArray(new JsonObject(), new JsonObject()));
        Require(ConfigBackup.LastImportErrorCount == 1, "HTTP 200 hid a failed series restore");
        passed++;
    }

    private static async Task Failure<TException>(string name,
        Func<int, Task<HttpResponseMessage>> failingPage, int maxIterations = 10_000)
        where TException : Exception
    {
        using var handler = new FakeHandler(index => index == 0
            ? Reply("{\"series\":[{\"id\":1}],\"has_more\":true}")
            : failingPage(index));
        using var http = new HttpClient(handler);
        try
        {
            await ConfigBackup.HarvestPaginatedAsync(http, "/api/v1/series", "series", maxIterations);
        }
        catch (TException)
        {
            Require(handler.Requests.Count == 2, name + ": failure did not occur on the second page");
            passed++;
            return;
        }
        throw new InvalidOperationException(name + ": returned a partial section instead of failing");
    }

    private static Task<HttpResponseMessage> Reply(string json) => Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
    {
        Content = new StringContent(json, Encoding.UTF8, "application/json")
    });

    private static void Require(bool condition, string failure)
    {
        if (!condition) throw new InvalidOperationException(failure);
    }

    private sealed class FakeHandler(Func<int, Task<HttpResponseMessage>> response) : HttpMessageHandler
    {
        internal List<Uri> Requests { get; } = [];

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            Requests.Add(request.RequestUri);
            return response(Requests.Count - 1);
        }
    }
}
