package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/google/uuid"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const (
	workspaceKey    = prefix + "workspace"
	agentKey        = prefix + "agent"
	conversationKey = prefix + "conversation"
	activeKey       = prefix + "active_attempt"
	lastUsedKey     = prefix + "last_used"
	workdirKey      = prefix + "workdir_id"
	supersededKey   = prefix + "superseded"
	replacementKey  = prefix + "replacement_attempt"
	provisionalKey  = prefix + "provisional"
	lastNodeKey     = prefix + "last_node"
	selectedNodeKey = "volume.kubernetes.io/selected-node"
)

var errSessionBusy = errors.New("session workdir is busy")
var errSessionDeleting = errors.New("session workdir is being deleted")

type session struct {
	name, key, generation, workdir string
	nodeName                       string
	uid                            types.UID
	reused, bound                  bool
	nextGeneration                 int64
}

func digest(parts ...string) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:20])
}

func (b *Backend) pvcs() core.PersistentVolumeClaimInterface {
	return b.core.PersistentVolumeClaims(b.config.Namespace)
}

func (b *Backend) acquire(ctx context.Context, attempt string, w execution.Workdir) (session, error) {
	if w.Conversation() == "" {
		return session{}, nil
	}
	key := digest(b.config.Owner, w.Workspace, w.Agent, w.Conversation())
	pvc, generation, err := b.latest(ctx, key, w)
	if err != nil {
		return session{}, err
	}
	if pvc == nil {
		return b.createSession(ctx, attempt, key, w, generation+1, false)
	}
	if pvc.Annotations[activeKey] != "" {
		return session{}, errSessionBusy
	}
	pvc.Annotations[activeKey] = attempt
	pvc.Annotations[lastUsedKey] = b.stamp()
	pvc, err = b.pvcs().Update(ctx, pvc, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return session{}, errSessionBusy
	}
	if err != nil {
		return session{}, err
	}
	s := sessionFrom(pvc, true)
	s.nextGeneration = generation + 1
	return s, nil
}

func (b *Backend) latest(ctx context.Context, key string, w execution.Workdir) (*v1.PersistentVolumeClaim, int64, error) {
	list, err := b.pvcs().List(ctx, matching(ownerLabel, b.config.Owner, sessionLabel, key))
	if err != nil {
		return nil, 0, err
	}
	var latest *v1.PersistentVolumeClaim
	var highest, highestUsable int64
	for i := range list.Items {
		p := &list.Items[i]
		generation, err := strconv.ParseInt(p.Labels[generationLabel], 10, 64)
		if err == nil {
			highest = max(highest, generation)
		}
		if provisional(p) {
			continue
		}
		if err != nil || generation <= 0 || !b.validSession(p, key, w) {
			return nil, 0, fmt.Errorf("invalid session PVC metadata")
		}
		if p.Annotations[replacementKey] != "" {
			return nil, 0, errSessionBusy
		}
		if generation > highestUsable && p.Annotations[supersededKey] == "" {
			latest, highestUsable = p, generation
		}
	}
	if latest != nil && latest.DeletionTimestamp != nil {
		return nil, 0, errSessionDeleting
	}
	return latest, highest, nil
}

func (b *Backend) validSession(p *v1.PersistentVolumeClaim, key string, w execution.Workdir) bool {
	a := p.Annotations
	return p.UID != "" && p.ResourceVersion != "" && len(p.OwnerReferences) == 0 &&
		p.Labels[ownerLabel] == b.config.Owner && p.Labels[sessionLabel] == key &&
		a[workspaceKey] == w.Workspace && a[agentKey] == w.Agent && a[conversationKey] == w.Conversation() &&
		a[workdirKey] != "" && p.Name == sessionName(key, p.Labels[generationLabel])
}

func sessionName(key, generation string) string {
	return "mc-work-" + key + "-" + generation
}

func (b *Backend) stamp() string { return b.now().UTC().Format(time.RFC3339Nano) }

func (b *Backend) createSession(ctx context.Context, attempt, key string, w execution.Workdir, generation int64, candidate bool) (session, error) {
	gen := strconv.FormatInt(generation, 10)
	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: sessionName(key, gen), Namespace: b.config.Namespace,
			Labels: map[string]string{ownerLabel: b.config.Owner, sessionLabel: key, generationLabel: gen},
			Annotations: map[string]string{workspaceKey: w.Workspace, agentKey: w.Agent, conversationKey: w.Conversation(),
				activeKey: attempt, lastUsedKey: b.stamp(), workdirKey: uuid.NewString()}},
		Spec: v1.PersistentVolumeClaimSpec{
			AccessModes: []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce},
			Resources:   v1.VolumeResourceRequirements{Requests: v1.ResourceList{v1.ResourceStorage: b.config.WorkdirSize}},
		},
	}
	if candidate {
		pvc.Annotations[provisionalKey] = "true"
	}
	if b.config.StorageClass != "" {
		pvc.Spec.StorageClassName = &b.config.StorageClass
	}
	pvc, err := b.pvcs().Create(ctx, pvc, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return session{}, errSessionBusy
	}
	if apierrors.IsForbidden(err) && strings.Contains(strings.ToLower(err.Error()), "quota") {
		return session{}, execution.Transient(err)
	}
	if err != nil {
		return session{}, err
	}
	return sessionFrom(pvc, false), nil
}

func provisional(p *v1.PersistentVolumeClaim) bool {
	return p.Annotations[provisionalKey] == "true"
}

func sessionFrom(p *v1.PersistentVolumeClaim, reused bool) session {
	node := p.Annotations[lastNodeKey]
	if node == "" {
		node = p.Annotations[selectedNodeKey]
	}
	return session{name: p.Name, key: p.Labels[sessionLabel], generation: p.Labels[generationLabel],
		workdir: p.Annotations[workdirKey], nodeName: node, uid: p.UID, reused: reused, bound: p.Spec.VolumeName != ""}
}

func matching(key, value, key2, value2 string) metav1.ListOptions {
	values := labels.Set{key: value}
	if key2 != "" {
		values[key2] = value2
	}
	return metav1.ListOptions{LabelSelector: values.String()}
}

func (b *Backend) clearActive(ctx context.Context, p *v1.PersistentVolumeClaim) error {
	delete(p.Annotations, activeKey)
	p.Annotations[lastUsedKey] = b.stamp()
	_, err := b.pvcs().Update(ctx, p, metav1.UpdateOptions{})
	return err
}

func (b *Backend) release(ctx context.Context, s session, attempt, replacement string) error {
	if s.name == "" {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := b.pvcs().Get(ctx, s.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) && replacement == "" {
			return nil
		}
		if err != nil {
			return err
		}
		if p.UID != s.uid || !b.ownsClaim(p) || p.DeletionTimestamp != nil {
			return fmt.Errorf("session PVC changed before release")
		}
		if p.Annotations[activeKey] == "" && p.Annotations[replacementKey] == replacement {
			return nil
		}
		if p.Annotations[activeKey] != attempt {
			return fmt.Errorf("session PVC reservation changed before release")
		}
		if replacement != "" {
			p.Annotations[replacementKey] = replacement
		}
		return b.clearActive(ctx, p)
	})
}
