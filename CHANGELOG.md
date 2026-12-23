# Changelog

## [0.9.0](https://github.com/google-gemini/gemini-api-cli/compare/v0.8.0...v0.9.0) (2026-12-23)


### Features

* add prompt_cache_key support to v1beta Interactions API ([6b0ec20](https://github.com/google-gemini/gemini-api-cli/commit/6b0ec203c814ab68bc1d7d33f64f0123e3dc0182))
* **interactions:** update sdk model enum ([06f6f30](https://github.com/google-gemini/gemini-api-cli/commit/06f6f30a842b047f7836052374d57ae7d9e93ce2))

## [0.8.0](https://github.com/google-gemini/gemini-api-cli/compare/v0.7.0...v0.8.0) (2026-12-17)


### Features

* **cli:** update default model for transcribe ([7481c50](https://github.com/google-gemini/gemini-api-cli/commit/7481c50fe9e3c4e9700dca2bb6503050e8493e5b))
* **cli:** update default models for music and decide ([cc296a9](https://github.com/google-gemini/gemini-api-cli/commit/cc296a926bf4b059dd175447a02d1a3698b064db))
* **envruntime:** add pre-read MaxReadBytes cap to SandboxFS ([0e43ed6](https://github.com/google-gemini/gemini-api-cli/commit/0e43ed631f93b6c25a38bd44dbabb64394accba8))
* expose "auto" video processing mode in Interactions API SDKs ([f91037c](https://github.com/google-gemini/gemini-api-cli/commit/f91037c98b3bcbae1fa8ef385287fe911207c765))
* expose `Agent.environment`, `Agent.environment_id`, and `AgentEnvironment` in the GenAI SDKs ([86ec5eb](https://github.com/google-gemini/gemini-api-cli/commit/86ec5eb9e68e0b0731ae874fa5f32117ddf13905))
* **interactions:** update sdk model enum ([5778e26](https://github.com/google-gemini/gemini-api-cli/commit/5778e263523e6c664f9d5dca6d9111fe0a744aca))
* **interactions:** update sdk model enum ([089f6c4](https://github.com/google-gemini/gemini-api-cli/commit/089f6c4e6c88922c1fcad787978348a3d27e9d1e))
* sync Speakeasy OpenAPI generator to v2.973.0 and regenerate SDKs ([7e61792](https://github.com/google-gemini/gemini-api-cli/commit/7e617922ddb7ffad82b7d272f94967b4dc08b437))


### Bug Fixes

* add missing experimental tags for managed agents, triggers, environments, and credentials to match python and TS. ([c2af6be](https://github.com/google-gemini/gemini-api-cli/commit/c2af6be1ceeca61e8d713c64d4ff0848a2b100c2))
* **cli:** run shell commands off the PullWorker receive loop ([915e875](https://github.com/google-gemini/gemini-api-cli/commit/915e87505f209ef4a58b23f83acfee6e6d975679))
* **interactions:** omit input-only cache_control from Interaction response models ([8b78914](https://github.com/google-gemini/gemini-api-cli/commit/8b78914e07ef6a81c15639c21ae870a66176e049))

## [0.7.0](https://github.com/google-gemini/gemini-api-cli/compare/v0.6.0...v0.7.0) (2026-12-09)


### Features

* Add image config, metadata, and citation fields to Interactions API ([1b8c37b](https://github.com/google-gemini/gemini-api-cli/commit/1b8c37bfec47fa60a6eb9f8a2a1a5792046db970))
* Add language_code to AudioTranscription and WordInfo ([eed5a1a](https://github.com/google-gemini/gemini-api-cli/commit/eed5a1a56c9ba9e0ad600fa1c0031f692b535d13))
* **cli:** add `gemini-api decide` for the Decisions API (`POST /v1beta/decisions`) ([fc0084d](https://github.com/google-gemini/gemini-api-cli/commit/fc0084dc514288e563b5a068ade3bc264e8c30a4))
* **cli:** guide API key setup in auth login and add Free Tier/billing error hints ([d0e4617](https://github.com/google-gemini/gemini-api-cli/commit/d0e46172b769209c6b54e4d0662216c875c9a04f))
* **cli:** make `gemini-nano-banana-3` the default image model and add transparency, masking, tasks, exact pixel sizes, input resolution, and multi-image output ([d2a695d](https://github.com/google-gemini/gemini-api-cli/commit/d2a695d8311b07dd8d02adb920c32dc8a5bbfa13))
* **interactions:** add request-level cache_control (mode = off) support ([2ba8c6f](https://github.com/google-gemini/gemini-api-cli/commit/2ba8c6f798da3177aae16005e510f4ed8d9230fd))

## [0.6.0](https://github.com/google-gemini/gemini-api-cli/compare/v0.5.1...v0.6.0) (2026-12-03)


### Features

* Add `stream_function_call_arguments` to `GenerationConfig` ([4ead9fd](https://github.com/google-gemini/gemini-api-cli/commit/4ead9fde4747000fcd04da0f56c93bbdb0f47a6e))
* Add `SystemInputStep` to the Interactions API ([7c19270](https://github.com/google-gemini/gemini-api-cli/commit/7c1927033b92fdef68fdaa28e78314afd070d966))
* add Agent Templates (`client.agents.templates`) and `agents.update` to the GenAI SDKs ([3996165](https://github.com/google-gemini/gemini-api-cli/commit/399616531b6d3089ac63a79f8d3391eb7c15f9f2))
* **cli:** support canonical environment runtime events and remove deprecated wire fields ([e4ca637](https://github.com/google-gemini/gemini-api-cli/commit/e4ca63761d7da8c2cb623febd9db0706c7fad3b3))
* **cli:** unframe SSE interaction errors and hint on agentic video rejections ([8c57edc](https://github.com/google-gemini/gemini-api-cli/commit/8c57edca258610a754e9bd166e8304bea224d278))

## Changelog
