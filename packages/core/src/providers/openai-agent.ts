import OpenAI from "openai";
import type { AgentModelRequest, AgentModelTurn, AgentTurnProvider } from "../agent-runtime";
import { providerEffort } from "../agent-runtime";
import { collectChatStream, isOpenRouterBaseUrl, openRouterRequestCacheControl, toWireMessages, turnFromChatResponse, withOpenRouterCacheControl, type ChatResponse, type ChatStreamChunk } from "./openai-compatible";
import { capabilitiesFor, type ModelCapabilities } from "./model-capabilities";
import { dialectForBaseUrl, type ChatDialect } from "./chat-dialects";
import { createStreamDeadline, streamTimeoutsFor } from "./stream-deadline";

/**
 * OpenAI adapter for the agent loop.
 *
 * Shares its wire handling with the other OpenAI-compatible adapters through `openai-compatible`,
 * because they speak the same Chat Completions protocol — the difference is the endpoint and the headers, not
 * the message shape. Two copies of that translation is two places for a tool-call bug to hide.
 */

/**
 * `timeoutMs` is the stream's *idle* timeout (longest silence between chunks), not a wall-clock
 * limit on the whole reply; see `streamTimeoutsFor` for how it maps onto the first-byte and overall
 * deadlines.
 */
export type OpenAIAgentOptions = {
  apiKey: string;
  model: string;
  baseURL?: string;
  timeoutMs?: number;
  defaultHeaders?: Record<string, string>;
  /** Which optional fields this vendor accepts; inferred from `baseURL` when not given. See `chat-dialects`. */
  dialect?: ChatDialect;
};

export type OpenAIChatCall = (body: Record<string, unknown>, signal: AbortSignal) => Promise<ChatResponse | AsyncIterable<ChatStreamChunk>>;

type ChatCall = OpenAIChatCall;

function usesInklingToolContract(model: string): boolean {
  return model === "thinkingmachines/inkling:free" || model === "thinkingmachines/inkling-small:free";
}

export class OpenAIAgentTurnProvider implements AgentTurnProvider {
  private readonly call: ChatCall;
  /** What this model can hold and produce, so the session sizes its budgets from the model. */
  readonly capabilities: ModelCapabilities;

  constructor(private readonly options: OpenAIAgentOptions, call?: ChatCall) {
    if (!options.apiKey.trim()) throw new Error("OPENAI_API_KEY is required");
    if (!options.model.trim()) throw new Error("OPENAI_MODEL is required");
    this.capabilities = capabilitiesFor(options.model);
    if (call) this.call = call;
    else {
      // Retry policy is centralized in BoundedAgentRuntime so attempt counts, cancellation and
      // messages stay truthful instead of being multiplied invisibly by the SDK.
      const client = new OpenAI({ apiKey: options.apiKey, ...(options.baseURL ? { baseURL: options.baseURL } : {}), ...(options.defaultHeaders ? { defaultHeaders: options.defaultHeaders } : {}), maxRetries: 0 });
      this.call = async (body, signal) => (await client.chat.completions.create(body as never, { signal })) as unknown as ChatResponse | AsyncIterable<ChatStreamChunk>;
    }
  }

  async complete(request: AgentModelRequest): Promise<AgentModelTurn> {
    if (!request.safetyIdentifier.trim()) throw new Error("safetyIdentifier is required");
    const inkling = usesInklingToolContract(this.options.model);
    const dialect = this.options.dialect ?? dialectForBaseUrl(this.options.baseURL);
    const body = {
      model: this.options.model,
      // OpenAI caches a stable prefix on its own; through OpenRouter, the Anthropic and Gemini
      // families only cache where a `cache_control` breakpoint says so.
      messages: isOpenRouterBaseUrl(this.options.baseURL)
        ? withOpenRouterCacheControl(toWireMessages(request.messages), this.options.model)
        : toWireMessages(request.messages),
      // Claude through OpenRouter: cache the whole request, tool calls and results included.
      ...(isOpenRouterBaseUrl(this.options.baseURL) && openRouterRequestCacheControl(this.options.model)
        ? { cache_control: openRouterRequestCacheControl(this.options.model) }
        : {}),
      ...(request.tools.length > 0 ? {
        tools: request.tools.map((tool) => ({ type: "function", function: { name: tool.name, description: tool.description, parameters: tool.inputSchema } })),
      } : {}),
      // Inkling's OpenRouter endpoint advertises tools, but not tool_choice or parallel tool
      // calls, and it accepts max_tokens rather than max_completion_tokens. Sending the broader
      // OpenAI contract makes the request fail before Inkling can call a single tool.
      ...(inkling || request.tools.length === 0 ? {} : {
        ...(dialect.toolChoice ? { tool_choice: "auto" } : {}),
        ...(dialect.parallelToolCalls ? { parallel_tool_calls: true } : {}),
      }),
      [inkling ? "max_tokens" : dialect.maxTokensField]: request.maxOutputTokens,
      ...(dialect.safetyIdentifier ? { safety_identifier: request.safetyIdentifier } : {}),
      // The documented routing hint for prompt caching, and the replacement for the deprecated
      // `user` field. Stable for the whole session, which is what makes it useful: cached prefixes
      // are routed by this key, and a per-request value would scatter them across shards and hit
      // nothing. This path had not sent one before.
      // Sent only where the vendor documents it; see `chat-dialects`.
      ...(dialect.promptCacheKey ? { prompt_cache_key: request.safetyIdentifier } : {}),
      // Effort is only sent when the caller asked for one and the model accepts the field.
      // Reasoning tokens bill as output and share the output budget, so this is a direct spend
      // control, not a quality preference.
      ...(request.effort && this.capabilities.supportsEffort ? { reasoning_effort: providerEffort(request.effort) } : {}),
      // Streaming is unconditional. `max_completion_tokens` is now sized from what the model can
      // really write, and an unstreamed reply that large risks the SDK's HTTP timeout — the call is
      // billed and the answer lost. `include_usage` travels with it because on Chat Completions a
      // streamed response reports no usage without it, and the accounting is not optional.
      stream: true,
      ...(dialect.streamOptions ? { stream_options: { include_usage: true } } : {}),
    };
    // Deadlines that follow the stream rather than the clock: a long, healthy generation is never
    // cut off mid-answer, while a stalled connection still fails promptly.
    const deadline = createStreamDeadline({ ...streamTimeoutsFor(this.options.timeoutMs), signal: request.signal });
    try {
      const response = await deadline.race(this.call(body, deadline.signal));
      return turnFromChatResponse(
        Symbol.asyncIterator in Object(response)
          ? await collectChatStream(deadline.wrap(response as AsyncIterable<ChatStreamChunk>), request.onTextDelta, request.onOutputProgress, request.onToolCallProgress)
          : (response as ChatResponse),
      );
    } catch (error) {
      // The SDK reports its own abort as APIUserAbortError, which reads as "you cancelled". When the
      // abort was a deadline, the deadline is what the user needs to see.
      if (deadline.timedOut) throw deadline.timedOut;
      throw error;
    } finally {
      deadline.dispose();
    }
  }
}
