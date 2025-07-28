# NATS Provider

A comprehensive Go library that provides a unified interface for interacting with NATS and JetStream functionality.

[![Go Reference](https://pkg.go.dev/badge/github.com/inovacc/nats-provider.svg)](https://pkg.go.dev/github.com/inovacc/nats-provider)
[![Go Report Card](https://goreportcard.com/badge/github.com/inovacc/nats-provider)](https://goreportcard.com/report/github.com/inovacc/nats-provider)
[![License](https://img.shields.io/github/license/inovacc/nats-provider)](LICENSE)

## Overview

NATS Provider is a Go library that simplifies working with NATS and JetStream by providing a unified, easy-to-use interface. It abstracts away the complexity of the underlying NATS client and provides specialized providers for different NATS features:

- **Core Messaging**: Publish/subscribe and request/reply patterns
- **Key-Value Store**: Simple key-value operations with watch capability
- **Object Store**: Binary object storage
- **Stream Processing**: Stream creation and management
- **Configuration**: Distributed configuration with watch capability
- **File Operations**: File storage and retrieval with watch capability

## Features

- **Unified Interface**: Consistent API across all NATS functionality
- **Authentication**: Support for various authentication methods including NKey
- **Tenant Management**: Multi-tenant support with isolated resources
- **Watch Capability**: Real-time updates for key-value and file changes
- **Error Handling**: Comprehensive error handling and reporting
- **Testing Utilities**: Helpers for integration testing with NATS

## Installation

```bash
go get github.com/inovacc/nats-provider
```

## Quick Start

### Basic Usage

```go
package main

import (
    "fmt"
    "log"

    "github.com/inovacc/nats-provider"
)

func main() {
    // Create a new NATS provider
    provider, err := natsprovider.NewNATSProvider("nats://localhost:4222")
    if err != nil {
        log.Fatalf("Failed to create NATS provider: %v", err)
    }

    // Publish a message
    err = provider.Core().Publish("greetings", []byte("Hello, World!"), nil)
    if err != nil {
        log.Fatalf("Failed to publish message: %v", err)
    }

    // Subscribe to messages
    _, err = provider.Core().Subscribe("greetings", func(msg *natsprovider.Message) {
        fmt.Printf("Received: %s\n", string(msg.Data))
    })
    if err != nil {
        log.Fatalf("Failed to subscribe: %v", err)
    }

    // Keep the application running
    select {}
}
```

### Key-Value Store

```go
// Get a key-value provider
kv, err := provider.KeyValue()
if err != nil {
    log.Fatalf("Failed to get KV provider: %v", err)
}

// Set a value
err = kv.Set("config.timeout", "5000")
if err != nil {
    log.Fatalf("Failed to set value: %v", err)
}

// Get a value
value, err := kv.Get("config.timeout")
if err != nil {
    log.Fatalf("Failed to get value: %v", err)
}
fmt.Printf("Timeout: %s\n", value)

// Watch for changes
err = kv.Watch("config.*", func(key, value string) {
    fmt.Printf("Config changed: %s = %s\n", key, value)
})
if err != nil {
    log.Fatalf("Failed to watch: %v", err)
}
```

### Object Store

```go
// Get an object store provider
objStore, err := provider.ObjectStore()
if err != nil {
    log.Fatalf("Failed to get object store provider: %v", err)
}

// Store an object
data := []byte("This is a test object")
_, err = objStore.PutObject("test.txt", data)
if err != nil {
    log.Fatalf("Failed to store object: %v", err)
}

// Retrieve an object
retrievedData, err := objStore.GetObject("test.txt")
if err != nil {
    log.Fatalf("Failed to retrieve object: %v", err)
}
fmt.Printf("Retrieved: %s\n", string(retrievedData))
```

## Authentication

The library supports multiple authentication methods:

### Basic Authentication

```go
provider, err := natsprovider.NewNATSProvider("nats://username:password@localhost:4222")
```

### NKey Authentication

```go
// Using the pkg/nats implementation
cfg := nats.Config{
    URL:      "nats://localhost:4222",
    Name:     "my-client",
    NKeySeed: "SUAABCDEFGHIJKLMNOPQRSTUVWXYZ",
    Timeout:  5 * time.Second,
}

client, err := nats.InitializeTenantClient(cfg, "username", "password")
```

## Advanced Usage

For more advanced usage examples, see the [examples](./examples) directory.

## Architecture

The library is organized around the Provider interface, which acts as a facade for accessing specialized providers:

```
Provider
├── CoreProvider (messaging)
├── KeyValueProvider (key-value storage)
├── ObjectStoreProvider (binary object storage)
├── StreamProvider (stream processing)
├── ConfigProvider (configuration management)
└── FileProvider (file operations)
```

Each provider implements a specific set of functionality related to its domain.

## Configuration

The library supports various configuration options:

```go
// Using the pkg/nats implementation
cfg := nats.Config{
    URL:      "nats://localhost:4222", // NATS server URL
    Name:     "my-client",             // Client name
    NKeySeed: "...",                   // NKey seed for authentication
    Timeout:  5 * time.Second,         // Connection timeout
    Username: "user",                  // Username for authentication
    Password: "pass",                  // Password for authentication
}
```

## Testing

The library includes utilities for testing with NATS:

```go
import "github.com/inovacc/nats-provider/pkg/testutils"

func TestWithNATS(t *testing.T) {
    // Start a NATS server for testing
    natsContainer := testutils.StartNATSServer(t)
    
    // Use the NATS URL in your tests
    provider, err := natsprovider.NewNATSProvider(natsContainer.URL)
    // ...
}
```

## Contributing

Contributions are welcome! Please feel free to submit a Pull Request.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## License

This project is licensed under the [MIT License](LICENSE).

## Acknowledgements

- [NATS.io](https://nats.io/) - The messaging system this library is built upon
- [JetStream](https://docs.nats.io/nats-concepts/jetstream) - The persistence layer for NATS