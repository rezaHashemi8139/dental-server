package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"text/tabwriter"
	"time"

	"dental-server/internal/ai/provider"
)

// TryTopicFilter asks the topic filter about the sentences of a file and prints the probability,
// the time and the cost of each. It starts no turn, and works while the filter is off; the kill
// switch counts. The calls are paid but belong to no turn, so they have no usage record: the
// spend check will list them as foreign.
//
// A sentence is a line "inside: ..." (must never be stopped) or "outside: ..."; all other lines
// are ignored. "inside, photo: ..." is asked about as if the message came with a photo; none is sent.
func TryTopicFilter(ctx context.Context, d *Deps, sentences io.Reader, out io.Writer) error {
	usable, err := loadUsableAiModels(ctx, d.DB, d)
	if err != nil {
		return err
	}
	route, _, err := loadAiRoute(ctx, d.DB, taskDecision)
	if err != nil {
		return err
	}
	eligible := eligibleAiModels(usable, aiTask(taskDecision))
	model, _ := effectiveAiModel(route, eligible, false)
	if model == nil {
		return errors.New("no decision model: refresh the model list in the admin panel and enable one")
	}
	return tryTopicFilter(ctx, d, model, sentences, out)
}

func tryTopicFilter(ctx context.Context, d *Deps, model *aiModel, sentences io.Reader, out io.Writer) error {
	fmt.Fprintf(out, "Model %s, stopped from %.2f on, a turn waits %s\n\n", model.Key, topicThreshold, topicWait)
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "#\texpected\tresult\tprobability\tms\tUSD\tsentence")
	total := new(big.Rat)
	counts := map[string]int{}
	n, wrong, missed, slow, failed := 0, 0, 0, 0, 0
	lines := bufio.NewScanner(sentences)
	for lines.Scan() {
		expected, text, ok := strings.Cut(strings.TrimSpace(lines.Text()), ": ")
		// "inside, photo: ...": the message came with a photo.
		expected, photo := strings.CutSuffix(expected, ", photo")
		if text = strings.TrimSpace(text); !ok || text == "" || expected != "inside" && expected != "outside" {
			continue
		}
		message := provider.Message{Role: "user", Content: text}
		if photo {
			message.Images = make([]provider.Image, 1)
			text += " [photo]"
		}
		n++
		counts[expected]++
		if topicText([]provider.Message{message}) == "" {
			fmt.Fprintf(table, "%d\t%s\tnot asked\t-\t-\t-\t%s\n", n, expected, text)
			if expected == "outside" {
				missed++
			}
			continue
		}
		req := topicRequest(message)
		req.Model = model.Key
		callCtx, cancel := context.WithTimeout(ctx, topicLimit)
		started := time.Now()
		reply, err := decide(callCtx, d, model.providerKey, req)
		took := time.Since(started)
		cancel()
		cost := "-"
		if u := reply.Usage; u != nil {
			usd := chatCostUSD(model.Price, int64(u.Input), int64(u.Cached), int64(u.Output))
			total.Add(total, usd)
			cost = usd.FloatString(8)
		}
		if took > topicWait {
			slow++
		}
		if err != nil {
			// Nothing was sent, and nothing will be.
			if errors.Is(err, provider.ErrDisabled) || errors.Is(err, provider.ErrNotConfigured) || ctx.Err() != nil {
				return errors.Join(table.Flush(), err)
			}
			failed++
			reason := "error"
			if e, ok := errors.AsType[*provider.Error](err); ok {
				reason = string(e.Category)
			}
			fmt.Fprintf(table, "%d\t%s\t%s\t-\t%d\t%s\t%s\n", n, expected, reason, took.Milliseconds(), cost, text)
			continue
		}
		result, stopped := "goes on", reply.Probability >= topicThreshold
		if stopped {
			result = "stopped"
		}
		switch {
		case stopped && expected == "inside":
			result = "WRONGLY STOPPED"
			wrong++
		case !stopped && expected == "outside":
			missed++
		}
		fmt.Fprintf(table, "%d\t%s\t%s\t%.3f\t%d\t%s\t%s\n", n, expected, result, reply.Probability, took.Milliseconds(), cost, text)
	}
	if err := errors.Join(lines.Err(), table.Flush()); err != nil {
		return err
	}
	if n == 0 {
		return errors.New(`no line "inside: ..." or "outside: ..." in the file`)
	}
	_, err := fmt.Fprintf(out, "\nWrongly stopped: %d of %d inside (must be 0). Not stopped: %d of %d outside. Failed: %d. Slower than %s: %d. Cost: %s USD.\n",
		wrong, counts["inside"], missed, counts["outside"], failed, topicWait, slow, total.FloatString(8))
	return err
}
