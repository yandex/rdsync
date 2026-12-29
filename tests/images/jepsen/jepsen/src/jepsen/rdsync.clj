(ns jepsen.rdsync
  "Tests for rdsync"
  (:require [jepsen [checker :as checker]
                    [client :as client]
                    [generator :as gen]
                    [role :as role]
                    [tests :as tests]]
            [jepsen.rdsync.checker :as check]
            [jepsen.rdsync.nemesis :as faults])
  (:import [jepsen.rdsync.waitquorum WaitQuorumJedis]
           [redis.clients.jedis.exceptions JedisDataException JedisException]))

(defn- add!
  [^WaitQuorumJedis conn op]
  (try
    (.set conn (str (:value op)) "1")
    (try
      (assoc op :type :ok :replicas (.waitQuorum conn))
      (catch JedisException e
        (assoc op :type :info :set-accepted? true :error (.getMessage e))))
    (catch JedisDataException e
      (assoc op :type :fail :error (.getMessage e)))))

(defrecord ValkeyClient [node]
  client/Client
  (open! [this _ node] (assoc this :node node))
  (setup! [this _] this)
  (invoke! [_ _ op]
    (try
      (with-open [conn (WaitQuorumJedis. (str "redis://:functestpassword@" node ":6379/"))]
        (case (:f op)
          :add (add! conn op)
          :read (assoc op :type :ok
                       :value (into #{} (map #(Long/parseLong %)) (.keys conn "*")))))
      (catch JedisException e
        (assoc op :type (if (= :read (:f op)) :fail :info) :error (.getMessage e)))))
  (close! [_ _])
  (teardown! [_ _]))

(defn- adds [phase]
  (fn [_ ctx] {:f :add :phase phase :value (:next-id ctx)}))

(defn- probe [phase]
  (->> (adds phase)
       (gen/stagger 1/10)
       (gen/time-limit 120)
       gen/clients))

(defn- after-replicated-write
  [phase workload]
  (gen/on-update
    (fn [this test ctx op]
      (if (check/replicated? op)
        workload
        (update this :gen gen/update test ctx op)))
    (probe phase)))

(defn- startup
  [primary workload]
  (after-replicated-write
    :warmup
    (gen/phases
      (gen/nemesis {:type :info :f :disconnect-replicas :value primary})
      (after-replicated-write :reconnect workload))))

(defn workload
  [valkey zookeeper {:keys [load-seconds fault-seconds read-seconds]
                     :or {load-seconds 3600 fault-seconds 60 read-seconds 600}}]
  (let [primary (first valkey)]
    (->> (gen/phases
           (gen/nemesis (faults/isolate-replicas valkey zookeeper))
           (gen/until check/zero-replica-ack? (probe :isolated))
           (gen/nemesis [{:type :info :f :pause :value primary :programs [:valkey :rdsync]}
                         {:type :info :f :stop}])
           (->> (adds :fenced)
                (gen/stagger 1/10)
                (gen/on-threads (set (range 1 (count valkey))))
                (gen/time-limit 120)
                gen/clients)
           (gen/nemesis [{:type :info :f :check-primary :value (second valkey)}
                         {:type :info :f :resume}])
           (gen/until check/replicated? (probe :rejoin))

           (->> (adds :load)
                (gen/stagger 1/50)
                (gen/nemesis (faults/cycles valkey zookeeper fault-seconds))
                (gen/time-limit load-seconds))

           (gen/nemesis faults/heal)
           (gen/until check/replicated? (probe :recovery))
           (->> (gen/repeat {:f :read})
                (gen/delay 10)
                (gen/time-limit read-seconds)
                gen/each-node
                gen/clients))
         (startup primary)
         (gen/track :next-id 1 (fn [id op]
                                 (if (and (= :invoke (:type op)) (= :add (:f op)))
                                   (inc id)
                                   id)))
         (role/restrict-generator :valkey)
         gen/with-node)))

(defn rdsync-test
  [valkey-nodes zookeeper-nodes]
  (assoc tests/noop-test
         :name      "rdsync"
         :nodes     (into valkey-nodes zookeeper-nodes)
         :roles     {:valkey valkey-nodes :zookeeper zookeeper-nodes}
         :ssh       {:private-key-path "/root/.ssh/id_rsa"
                     :strict-host-key-checking false :password ""}
         :client    (client/timeout 5000 (->ValkeyClient nil))
         :nemesis   (faults/faults)
         :generator (workload valkey-nodes zookeeper-nodes {})
         :checker   (checker/compose {:set check/rdsync-set
                                      :progress check/progress})))
