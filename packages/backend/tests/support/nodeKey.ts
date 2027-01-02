/** A Node's mesh endpoint key: the Ed25519 pair and the hex public key that names the endpoint. */
export type NodeKey = { pair: CryptoKeyPair; id: string };

export async function newKey(): Promise<NodeKey> {
  const pair = await crypto.subtle.generateKey("Ed25519", true, ["sign", "verify"]);
  const raw = new Uint8Array(await crypto.subtle.exportKey("raw", pair.publicKey));
  return { pair, id: Array.from(raw, (b) => b.toString(16).padStart(2, "0")).join("") };
}

/** The base64 signature a Node publishes to prove it holds `key`. */
export async function signWithKey(key: NodeKey, message: string) {
  const signature = await crypto.subtle.sign(
    "Ed25519",
    key.pair.privateKey,
    new TextEncoder().encode(message),
  );
  return btoa(String.fromCharCode(...new Uint8Array(signature)));
}
