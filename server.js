const http = require("http");

const { createTmdbProxyHandler } = require("./src/tmdbProxy");
const { logLine } = require("./src/log");

const port = Number.parseInt(process.env.PORT || "3000", 10);
const host = process.env.HOST || "0.0.0.0";
const shutdownTimeoutMs = Number.parseInt(
	process.env.SHUTDOWN_TIMEOUT_MS || "10000",
	10,
);

const handler = createTmdbProxyHandler();

const server = http.createServer((req, res) => {
	handler(req, res).catch((error) => {
		logLine("error", "unhandled_error", {
			error_message: error?.message || String(error),
			error_stack: error?.stack,
		});
		if (!res.headersSent) {
			res.statusCode = 500;
			res.setHeader("Content-Type", "application/json; charset=utf-8");
		}
		res.end(
			JSON.stringify({
				error: "Internal Server Error",
			}),
		);
	});
});

let shuttingDown = false;
function shutdown(signal) {
	if (shuttingDown) return;
	shuttingDown = true;
	logLine("info", "shutdown.started", { signal });
	// 停止接收新连接，等 in-flight 请求完成
	server.close(() => {
		logLine("info", "shutdown.complete", {});
		process.exit(0);
	});
	// 兜底：超过宽限期强制退出，避免半死的长连接无限拖住进程
	setTimeout(() => {
		logLine("error", "shutdown.timeout", {
			timeout_ms: shutdownTimeoutMs,
		});
		process.exit(1);
	}, shutdownTimeoutMs).unref();
}

process.on("SIGTERM", () => shutdown("SIGTERM"));
process.on("SIGINT", () => shutdown("SIGINT"));

server.listen(port, host, () => {
	logLine("info", "startup", { host, port });
});
