package pgaot

// Data is the backend's data segment, data.bin decompressed: what, with the
// generated code, a build of the backend is. A Snapshot's saved header
// digests it so another backend build refuses the stream.
func Data() []byte { return wasm2goData_data_bin }
