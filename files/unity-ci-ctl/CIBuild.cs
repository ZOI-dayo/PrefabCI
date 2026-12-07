using System;
using System.IO;
using System.Linq;
using UnityEditor;
using UnityEditor.Build.Reporting;

public static class CIBuild
{
    public static void Build()
    {
        try
        {
            BuildInternal();
        }
        catch (Exception ex)
        {
            Console.Error.WriteLine($"[CIBuild] Fatal error: {ex}");
            EditorApplication.Exit(1);
        }
    }

    private static void BuildInternal()
    {
        var args = Environment.GetCommandLineArgs();
        string targetArg = GetArg(args, "-ciTarget") ?? "WebGL";
        string outputPath = GetArg(args, "-ciOutput") ?? "build/WebGL";
        string compArg = GetArg(args, "-ciWebGLCompression");
        string webglOptArg = GetArg(args, "-ciWebGLOptimization");

        BuildTarget target = targetArg switch
        {
            "WebGL" => BuildTarget.WebGL,
            "Win64" => BuildTarget.StandaloneWindows64,
            "OSX" => BuildTarget.StandaloneOSX,
            "Linux64" => BuildTarget.StandaloneLinux64,
            _ => throw new ArgumentException($"Unsupported -ciTarget: {targetArg}")
        };

        BuildTargetGroup group = BuildPipeline.GetBuildTargetGroup(target);
        if (EditorUserBuildSettings.activeBuildTarget != target)
        {
            Console.WriteLine($"[CIBuild] Switching active build target to {target}...");
            if (!EditorUserBuildSettings.SwitchActiveBuildTarget(group, target))
                throw new Exception($"[CIBuild] Failed to switch active build target to {target}. Check that the required build module is installed.");
        }

        if (target == BuildTarget.WebGL && !string.IsNullOrEmpty(compArg))
        {
            PlayerSettings.WebGL.compressionFormat = compArg.ToLowerInvariant() switch
            {
                "brotli" => WebGLCompressionFormat.Brotli,
                "gzip" => WebGLCompressionFormat.Gzip,
                "disabled" => WebGLCompressionFormat.Disabled,
                _ => throw new ArgumentException($"Unsupported -ciWebGLCompression: {compArg}")
            };
            Console.WriteLine($"[CIBuild] WebGL compressionFormat set to {PlayerSettings.WebGL.compressionFormat}");
        }

        if (target == BuildTarget.WebGL && !string.IsNullOrEmpty(webglOptArg))
        {
            ApplyWebGLOptimization(webglOptArg);
        }

        var addrType = Type.GetType("UnityEditor.AddressableAssets.Settings.AddressableAssetSettings, Unity.Addressables.Editor");
        if (addrType != null)
        {
            var outResType = Type.GetType("UnityEditor.AddressableAssets.Build.AddressablesPlayerBuildResult, Unity.Addressables.Editor");
            var outMethod = outResType != null
                ? addrType.GetMethod("BuildPlayerContent", new[] { outResType.MakeByRefType() })
                : null;
            if (outMethod != null)
            {
                Console.WriteLine("[CIBuild] Building Addressables player content...");
                object[] invokeArgs = new object[] { null };
                outMethod.Invoke(null, invokeArgs);
                var resultObj = invokeArgs[0];
                var errProp = resultObj?.GetType().GetProperty("Error");
                var errStr = errProp?.GetValue(resultObj) as string;
                if (!string.IsNullOrEmpty(errStr))
                    throw new Exception($"[CIBuild] Addressables build failed: {errStr}");
                Console.WriteLine("[CIBuild] Addressables build finished.");
            }
            else
            {
                var buildMethod = addrType.GetMethod("BuildPlayerContent", Type.EmptyTypes);
                if (buildMethod != null)
                {
                    Console.WriteLine("[CIBuild] Building Addressables player content...");
                    var ret = buildMethod.Invoke(null, null);
                    if (ret is bool ok && !ok)
                        throw new Exception("[CIBuild] Addressables build failed.");
                    Console.WriteLine("[CIBuild] Addressables build finished.");
                }
            }
        }

        var scenes = EditorBuildSettings.scenes
            .Where(s => s.enabled)
            .Select(s => s.path)
            .ToArray();

        if (scenes.Length == 0)
            throw new Exception("[CIBuild] No enabled scenes in EditorBuildSettings.");

        var outDir = Path.GetDirectoryName(outputPath);
        if (!string.IsNullOrEmpty(outDir))
            Directory.CreateDirectory(outDir);

        var options = new BuildPlayerOptions
        {
            scenes = scenes,
            locationPathName = outputPath,
            target = target,
            options = BuildOptions.None
        };

        Console.WriteLine($"[CIBuild] Starting BuildPlayer for {target} -> {outputPath} ({scenes.Length} scenes)...");
        BuildReport report = BuildPipeline.BuildPlayer(options);
        BuildSummary summary = report.summary;
        Console.WriteLine($"[CIBuild] Build result: {summary.result}, totalSize={summary.totalSize}, totalTime={summary.totalTime}, errors={summary.totalErrors}, warnings={summary.totalWarnings}");

        if (summary.result != BuildResult.Succeeded)
            throw new Exception($"[CIBuild] Build failed with result: {summary.result}");
    }

    private static void ApplyWebGLOptimization(string optArg)
    {
        string enumName = optArg.Trim().ToLowerInvariant() switch
        {
            "buildtimes" => "BuildTimes",
            "disksize" => "DiskSize",
            "disksizelto" => "DiskSizeLTO",
            "runtimespeed" => "RuntimeSpeed",
            "runtimespeedlto" => "RuntimeSpeedLTO",
            _ => null
        };
        if (enumName == null)
        {
            Console.WriteLine($"[CIBuild] Ignoring unknown -ciWebGLOptimization value: {optArg}");
            return;
        }
        try
        {
            var ubsType = Type.GetType("UnityEditor.WebGL.UserBuildSettings, UnityEditor.WebGL.Extensions");
            var optEnum = Type.GetType("UnityEditor.WebGL.WasmCodeOptimization, UnityEditor.WebGL.Extensions");
            var prop = ubsType?.GetProperty("codeOptimization");
            if (ubsType != null && optEnum != null && prop != null)
            {
                var val = Enum.Parse(optEnum, enumName, true);
                prop.SetValue(null, val);
                Console.WriteLine($"[CIBuild] WebGL codeOptimization set to {enumName}");
            }
        }
        catch (Exception ex)
        {
            Console.WriteLine($"[CIBuild] Could not set WebGL codeOptimization ({enumName}): {ex.Message}");
        }
    }

    private static string GetArg(string[] args, string name)
    {
        for (int i = 0; i < args.Length - 1; i++)
        {
            if (args[i] == name && !args[i + 1].StartsWith("-"))
                return args[i + 1];
        }
        return null;
    }
}
