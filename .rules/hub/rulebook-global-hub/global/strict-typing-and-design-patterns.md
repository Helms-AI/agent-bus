---
description: "Strict static typing, generics, Gang of Four, Enterprise Integration Patterns, and Atomic Design across all languages"
mode: always
priority: 12
locked: true
---

# Strict Typing, Generics & Design Patterns

All code written across every repository and language (TypeScript, Python, Go, Rust, Java, Kotlin, C#, Swift, etc.) MUST satisfy these invariants:

## Strict Static Typing & Generics
- **Maximum strictness:** Enable the strictest compiler/type-checker settings available (TS `strict: true`, `noUncheckedIndexedAccess`, `noImplicitOverride`; Python strict annotations with `Protocol`/`Generic`/`dataclass`/`TypedDict`; Go generics & typed structs; Rust strong newtypes & traits; strict nullability in JVM/.NET/Swift).
- **Zero untyped escapes:** Never use `any`, `as any`, `<any>`, untyped `Record<string, unknown>` / `map[string]any` / bare `dict` as public API contracts or return types, or type-suppression comments unless explicitly justified at an external FFI/deserialization boundary with immediate runtime schema validation.
- **Explicit named contracts:** Every exported function, public method, CLI action, RPC/MCP handler, and wire boundary MUST declare explicit named input/output interfaces, structs, discriminated unions, or generic types — never return inferred anonymous object literals without a named type definition.
- **Generics end-to-end:** Use generics and parametric polymorphism (`<TContract>`, `<TRegistry>`, `<TParams, TResult>`, `<TSubject>`) for containers, clients, ports, transports, pipelines, validators, and repositories so type safety flows end-to-end without casts.

## Gang of Four (GoF) Patterns
- Apply proven GoF patterns over ad-hoc branching or monolithic functions: **Creational** (Builder, Factory Method, Abstract Factory, DI/IoC Container), **Structural** (Adapter, Facade, Decorator, Composite, Proxy), and **Behavioral** (Strategy, Chain of Responsibility, Observer, Template Method, Command, Visitor).
- Program to interfaces/abstract base classes, prefer composition over deep inheritance, and keep concrete implementations hot-swappable.

## Enterprise Integration Patterns (`enterpriseintegrationpatterns.com`)
- Model cross-plugin, messaging, webhook, event, and workflow integrations explicitly using EIP: **Channels & Messaging** (Canonical Data Model, Envelope Wrapper, Message Channel, Publish-Subscribe Channel, Dead Letter Channel, Guaranteed Delivery / Idempotent Receiver, Correlation Identifier) and **Routing & Transformation** (Content-Based Router, Pipes and Filters, Message Translator, Message Filter, Splitter / Aggregator, Wire Tap, Claim Check).

## Atomic Design (Frontend UI)
- Structure all frontend/UI code into **Atoms** (token-driven primitives: buttons, badges, inputs, icons) -> **Molecules** (composed groups: form fields, search bars, metric cards) -> **Organisms** (domain sections: navbars, comparison grids, editors) -> **Templates** (page layout wireframes) -> **Pages** (route-bound views with state/data).
- Reuse shared design tokens and component primitives (`@ryanhelms/tokens`, `@ryanhelms/ui` where applicable) rather than duplicating ad-hoc styles or monolithic page components.
