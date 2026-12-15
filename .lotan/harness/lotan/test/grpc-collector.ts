// A loopback OTLP/gRPC test collector over cleartext HTTP/2 (h2c), built on node:http2 so the tests
// depend on no gRPC server package. It records each unary call's path, metadata and message and
// answers with an empty Export*ServiceResponse (full success) and grpc-status 0.
import { createServer } from "node:http2";
import type { IncomingHttpHeaders, ServerHttp2Session } from "node:http2";
import type { AddressInfo } from "node:net";

export interface GRPCCall {
  path: string;
  metadata: IncomingHttpHeaders;
  /** The request message without the 5-byte gRPC length prefix. */
  message: Buffer;
}

export interface GRPCCollector {
  port: number;
  calls: GRPCCall[];
  /** Resolves once a call to a path ending in suffix has arrived (or after ms). */
  waitFor(suffix: string, ms?: number): Promise<boolean>;
  close(): Promise<void>;
}

export const TRACE_EXPORT = "/opentelemetry.proto.collector.trace.v1.TraceService/Export";
export const METRICS_EXPORT = "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export";
export const LOGS_EXPORT = "/opentelemetry.proto.collector.logs.v1.LogsService/Export";

export async function grpcCollector(): Promise<GRPCCollector> {
  const calls: GRPCCall[] = [];
  const server = createServer();
  const sessions = new Set<ServerHttp2Session>();
  server.on("session", (s: ServerHttp2Session) => {
    sessions.add(s);
    s.on("close", () => sessions.delete(s));
  });
  server.on("stream", (stream, headers) => {
    const chunks: Buffer[] = [];
    stream.on("data", (c: Buffer) => chunks.push(c));
    stream.on("end", () => {
      const body = Buffer.concat(chunks);
      calls.push({ path: String(headers[":path"]), metadata: headers, message: body.subarray(5) });
      stream.respond({ ":status": 200, "content-type": "application/grpc" }, { waitForTrailers: true });
      stream.on("wantTrailers", () => stream.sendTrailers({ "grpc-status": "0" }));
      stream.end(Buffer.from([0, 0, 0, 0, 0]));
    });
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const port = (server.address() as AddressInfo).port;
  return {
    port,
    calls,
    async waitFor(suffix, ms = 3000) {
      const deadline = Date.now() + ms;
      while (Date.now() < deadline) {
        if (calls.some((c) => c.path.endsWith(suffix))) return true;
        await new Promise((r) => setTimeout(r, 20));
      }
      return false;
    },
    close: () =>
      new Promise<void>((r) => {
        server.close(() => r());
        // Drop the exporters' idle client sessions so close() returns promptly.
        for (const s of sessions) s.destroy();
      }),
  };
}
