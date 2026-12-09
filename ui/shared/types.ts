// Structured payload contracts shared with the Go daemon (internal/daemon/ui*.go).
export type Decision = "allow" | "ask" | "force_ask" | "deny";

export interface Checkpoint {
  id: string;
  kind: string;
  label: string;
  turnIndex: number;
  filesChanged: number;
  createdAt: number;
  conversationId: string;
}

export interface ToolEnvelope<T = unknown> {
  card?: string;
  view?: string;
  workspace?: string;
  data?: T;
  error?: string;
}

export interface CallResult<T = unknown> {
  ok: boolean;
  /** The envelope's data; set on success and, when the server sent it,
   * on a refusal too (isError with structured data). */
  data?: T;
  text: string;
  error?: string;
}
