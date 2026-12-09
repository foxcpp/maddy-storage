// Package body renders stored message parts back to their MIME form and opens
// their stored bytes, and stages new messages into the blob store.
//
// It is scoped to one message: the renderer never resolves a folder path or a
// message ID, it only works on the parts and buffers handed to it.
//
// Renderer writes stored parts out as MIME and reads their bytes back.
// Stager writes a new message's parts into the store and tracks the blobs whose
// lifecycle the caller's transaction owns.
// BlobGC disposes of blobs a failed write or a deleted message left behind.
//
// Renderer.Open is the only way part bytes are opened: it undoes the
// compression recorded on the part, so reading the store directly would serve
// compressed octets as content.
package body
