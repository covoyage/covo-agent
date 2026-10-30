package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"weak"
)

const maxToolSearchPreparations = 4096

type toolSearchPreparedDocument struct {
	definition  toolSearchDefinition
	document    toolSearchDocument
	frequencies map[string]int
}

// Only source-free immutable data is shared. Weak values cannot keep completed
// agents' schemas alive, and the bounded hash index contains no schema text.
type toolSearchPreparationPool struct {
	mu      sync.Mutex
	entries map[[32]byte]weak.Pointer[toolSearchPreparedDocument]
}

var sharedToolSearchPreparations toolSearchPreparationPool

func (pool *toolSearchPreparationPool) acquire(definition toolSearchDefinition) (*toolSearchPreparedDocument, error) {
	definition.Source = nil
	encoded, err := json.Marshal(definition)
	if err != nil {
		return nil, fmt.Errorf("encode tool %q: %w", definition.Name, err)
	}
	key := sha256.Sum256(encoded)
	pool.mu.Lock()
	cached := pool.entries[key].Value()
	pool.mu.Unlock()
	if cached != nil {
		return cached, nil
	}

	// JSON decoding and tokenization must not hold the shared index lock.
	prepared, err := prepareToolSearchDocument(encoded)
	if err != nil {
		return nil, fmt.Errorf("prepare tool %q: %w", definition.Name, err)
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if cached := pool.entries[key].Value(); cached != nil {
		return cached, nil
	}
	for key, entry := range pool.entries {
		if entry.Value() == nil {
			delete(pool.entries, key)
		}
	}
	if pool.entries == nil {
		pool.entries = make(map[[32]byte]weak.Pointer[toolSearchPreparedDocument])
	}
	if len(pool.entries) < maxToolSearchPreparations {
		pool.entries[key] = weak.Make(prepared)
	}
	return prepared, nil
}

func prepareToolSearchDocument(encoded []byte) (*toolSearchPreparedDocument, error) {
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var frozen toolSearchDefinition
	if err := decoder.Decode(&frozen); err != nil {
		return nil, err
	}
	parameters, err := json.Marshal(frozen.Parameters)
	if err != nil {
		return nil, err
	}
	text := frozen.Name + " " + frozen.Description + " " + strings.Join(frozen.RetrievalTerms, " ") + " " + strings.Join(toolSearchSchemaText(frozen.Parameters), " ")
	tokens := toolSearchTokens(text)
	frequencies := make(map[string]int)
	for _, token := range tokens {
		frequencies[token]++
		if stem := toolSearchStemKey(token); stem != "" {
			frequencies[stem]++
		}
	}
	summary, _, _ := strings.Cut(frozen.Description, "\n")
	summary, _, _ = strings.Cut(summary, ". ")
	summaryTerms := make(map[string]bool)
	for _, token := range toolSearchTokens(frozen.Name + " " + summary + " " + strings.Join(frozen.RetrievalTerms, " ")) {
		summaryTerms[token] = true
		if stem := toolSearchStemKey(token); stem != "" {
			summaryTerms[stem] = true
		}
	}
	return &toolSearchPreparedDocument{
		definition: frozen,
		document: toolSearchDocument{
			name: frozen.Name, nameTokens: toolSearchTokens(frozen.Name), nameStem: toolSearchStemKey(strings.ToLower(frozen.Name)),
			summaryTerms: summaryTerms, termFrequencies: frequencies, description: frozen.Description,
			parameters: parameters, length: len(tokens),
		},
		frequencies: frequencies,
	}, nil
}
