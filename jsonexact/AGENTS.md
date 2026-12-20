# JSON number invariants

- Opt in only for numeric tokens decoded into `any`. Keep each token valid after the caller mutates its input or advances the decoder.
- Leave EOF policy, conversion to IDs, and numeric equality to the caller.
