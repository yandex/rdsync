(ns jepsen.rdsync.checker
  (:require [clojure.set :as set]
            [jepsen.checker :as checker]
            [jepsen.history :as h]
            [jepsen.util :as util]))

(defn- collect-set
  [state {:keys [f type node value phase]}]
  (case f
    :add (case type
           :invoke (cond-> (-> state (update :attempts conj value) (assoc :reads {}))
                     (= :fenced phase) (update :probes conj value))
           :ok     (update state :adds conj value)
           :fail   (update state :failed conj value)
           :info   state)
    :read (if (and (= :ok type) (set? value))
            (assoc-in state [:reads node] value)
            state)
    state))

(def rdsync-set
  (reify checker/Checker
    (check [_ test history _]
      (let [nodes (get-in test [:roles :valkey])
            {:keys [attempts adds failed probes reads]}
            (reduce collect-set {:attempts #{} :adds #{} :failed #{} :probes #{} :reads {}} history)
            reads       (select-keys reads nodes)
            missing     (set/difference (set nodes) (set (keys reads)))
            seen        (reduce set/union #{} (vals reads))
            common      (reduce set/intersection seen (vals reads))
            lost        (if (seq reads) (set/difference adds common) #{})
            unexpected  (set/difference seen (set/difference attempts failed probes))
            recovered   (set/difference seen adds unexpected)
            expected    (set/union adds seen)
            errors      (cond-> []
                          (empty? attempts) (conj :no-write-attempts)
                          (empty? adds) (conj :no-acknowledged-writes)
                          (or (empty? reads) (seq missing)) (conj :missing-reads)
                          (seq lost) (conj :lost-writes)
                          (seq unexpected) (conj :unexpected-writes)
                          (not= common seen) (conj :divergent-reads))]
        {:valid?             (empty? errors)
         :errors             errors
         :attempt-count      (count attempts)
         :acknowledged-count (count adds)
         :failed-count       (count failed)
         :lost-count         (count lost)
         :unexpected-count   (count unexpected)
         :recovered-count    (count recovered)
         :missing-nodes      missing
         :read-counts        (update-vals reads count)
         :lost               (util/integer-interval-set-str lost)
         :unexpected         (util/integer-interval-set-str unexpected)
         :recovered          (util/integer-interval-set-str recovered)
         :missing-by-node    (update-vals reads
                               #(util/integer-interval-set-str (set/difference expected %)))}))))

(defn replicated?
  [op]
  (and (= :add (:f op)) (h/ok? op) (pos-int? (:replicas op))))

(defn zero-replica-ack?
  [op]
  (and (= :add (:f op)) (h/ok? op) (= 0 (:replicas op))))

(defn- observe
  [state {:keys [f phase time node exception] :as op}]
  (cond
    exception (update state :exception #(or % (select-keys op [:f :node :error])))
    (and (= f :check-primary) (map? (:value op))) (assoc state :view (:value op))
    (and (= f :disconnect-replicas) (int? (:value op))) (assoc state :disconnected (:value op))
    (= f :add)
    (cond-> state
      (h/ok? op)             (update-in [:acks phase] (fnil inc 0))
      (replicated? op)       (update :replicated conj phase)
      (zero-replica-ack? op) (update-in [:single phase] (fnil inc 0))
      (and (= :isolated phase) (zero-replica-ack? op)) (update :isolated conj node)
      (and (= :fenced phase) (h/invoke? op)) (update :probed conj node)
      (and (= :fenced phase) (or (h/ok? op) (:set-accepted? op))) (update :unsafe conj node)
      (and (= :load phase) (h/invoke? op)) (assoc :start (or (:start state) time) :end time)
      (and (= :load phase) (h/ok? op))
      (update :available conj (quot (- time (:start state)) 1000000000)))
    :else state))

(defn- longest-gap
  [intervals available]
  (->> (concat [-1] (sort available) [intervals])
       (partition 2 1)
       (map (fn [[left right]] (- right left 1)))
       (reduce max 0)))

(defn- progress-errors
  [test {:keys [acks replicated disconnected view isolated probed unsafe]}]
  (let [[primary & replicas] (get-in test [:roles :valkey])]
    (cond
      (not (replicated :warmup)) [:no-replicated-write-at-startup]
      (not (pos-int? disconnected)) [:no-replica-disconnected]
      (not (replicated :reconnect)) [:no-replicated-write-after-reconnect]
      :else
      (cond-> []
        (not= #{primary} isolated) (conj :missing-single-node-write)
        (not= (set replicas) probed) (conj :missing-replica-probes)
        (seq unsafe) (conj :replica-accepted-write)
        (not= primary (:master view)) (conj :primary-not-retained)
        (not= [primary] (:active-nodes view)) (conj :wrong-active-nodes)
        (not (contains? (set replicas) (:manager view))) (conj :no-new-manager)
        (not (replicated :rejoin)) (conj :no-replicated-write-after-rejoin)
        (zero? (:load acks 0)) (conj :no-writes-during-load)
        (not (replicated :recovery)) (conj :no-replicated-write-after-healing)))))

(def progress
  (reify checker/Checker
    (check [_ test history _]
      (let [{:keys [acks single start end available view exception disconnected unsafe] :as state}
            (reduce observe {:acks {} :replicated #{} :single {} :available #{}
                             :isolated #{} :probed #{} :unsafe #{}} history)
            intervals (if start (inc (quot (- end start) 1000000000)) 0)
            available (into #{} (map #(min % (dec intervals))) available)
            errors (cond-> (progress-errors test state)
                     exception (conj :unhandled-exception))]
        {:valid? (empty? errors)
         :errors errors
         :acknowledged-by-phase acks
         :zero-replica-acks single
         :replicas-disconnected disconnected
         :dcs-while-paused view
         :unsafe-writers unsafe
         :load-seconds intervals
         :available-seconds (count available)
         :longest-write-gap-seconds (longest-gap intervals available)
         :write-availability (if (zero? intervals) 0.0 (/ (double (count available)) intervals))
         :first-exception exception}))))
