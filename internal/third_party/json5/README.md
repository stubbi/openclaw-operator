# JSON5 decoder

The parser and scanner come from [github.com/ofershap/json5](https://github.com/ofershap/json5/tree/e9ef8eaef481) at commit e9ef8eaef481 under the MIT license.

This copy keeps only the decoder paths used by the operator. The string scanner reads exactly four digits after a Unicode escape and combines UTF-16 surrogate pairs. Hex integers are decoded with JavaScript-compatible float64 rounding. The controller tests cover these cases against the behavior of the previous JavaScript JSON5 CLI.

The decoder rejects container nesting beyond 256 levels before entering the next array or object. Counting the root as level one also bounds the depth of the operator's later normalization and JSON encoding.
