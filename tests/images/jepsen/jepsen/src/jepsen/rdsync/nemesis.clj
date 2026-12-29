(ns jepsen.rdsync.nemesis
  (:require [clojure.string :as str]
            [jepsen.control :as control]
            [jepsen.generator :as gen]
            [jepsen.nemesis :as nemesis]
            [jepsen.random :as rand]))

(defn- switch!
  [test node]
  (control/with-node test node
    (try
      (control/exec :timeout :-k 2 10 :rdsync :switch :--to node :--wait :0s)
      (catch clojure.lang.ExceptionInfo e
        (if (#{1 2 124 137} (:exit (ex-data e)))
          [:switch-unavailable (:exit (ex-data e))]
          (throw e))))))

(defn- dcs-view
  [info]
  {:master (second (re-find #"(?m)^master: (\S+)$" info))
   :manager (second (re-find #"(?m)^manager: (\S+)$" info))
   :active-nodes (->> (str/split-lines info)
                      (drop-while #(not= "active_nodes:" %))
                      rest
                      (take-while #(str/starts-with? % "- "))
                      (mapv #(subs % 2)))})

(defn- processes
  []
  (let [paused (atom nil)
        resume! (fn [test]
                  (when-let [[node programs] @paused]
                    (control/with-node test node
                      (apply control/exec :supervisorctl :signal :CONT programs))
                    (reset! paused nil)
                    node))]
    (reify nemesis/Nemesis
      (setup! [this _] this)
      (invoke! [_ test {:keys [f value programs] :or {programs [:valkey]} :as op}]
        (case f
          :switch (assoc op :value [value (switch! test value)])
          :disconnect-replicas
          (control/with-node test value
            (assoc op :value
                   (parse-long (control/exec :valkey-cli :--no-auth-warning :-a "functestpassword"
                                             :-e :--raw :client :kill :type :replica))))
          :kill (control/with-node test value
                  (control/exec :supervisorctl :signal :KILL :rdsync)
                  op)
          :pause (control/with-node test value
                   (when-not (compare-and-set! paused nil [value programs])
                     (throw (ex-info "Previous pause was not healed" {:paused @paused})))
                   (apply control/exec :supervisorctl :signal :STOP programs)
                   op)
          :resume (assoc op :value (resume! test))
          :check-primary
          (control/with-node test value
            (assoc op :value (dcs-view (control/exec :timeout :-k 2 30 :rdsync :info))))))
      (teardown! [_ test] (resume! test)))))

(defn faults []
  (nemesis/compose {#{:switch :disconnect-replicas :kill :pause :resume :check-primary} (processes)
                    #{:start :stop} (nemesis/partitioner)}))

(defn isolate-replicas
  [[primary & replicas] zookeeper]
  {:type :info :f :start :fault :isolate-replicas
   :value (nemesis/complete-grudge [replicas (conj zookeeper primary)])})

(def heal [{:type :info :f :stop}
           {:type :info :f :resume}])

(defn- fault
  [valkey zookeeper kind]
  (let [nodes (into valkey zookeeper)]
    (if (#{:pause :kill :switch} kind)
      {:type :info :f kind :value (rand/nth valkey)}
      {:type :info :f :start :fault kind
       :value (case kind
                :halves (nemesis/complete-grudge (nemesis/bisect (rand/shuffle nodes)))
                :ring (nemesis/majorities-ring nodes)
                :one (nemesis/complete-grudge (nemesis/split-one nodes))
                :dcs (hash-map (rand/nth valkey) (set zookeeper)))})))

(defn cycles
  [valkey zookeeper seconds]
  (fn []
    (let [kinds (take 2 (rand/shuffle [:halves :ring :one :dcs :switch :kill :pause]))]
      (concat (map #(fault valkey zookeeper %) kinds)
              [(gen/sleep seconds)]
              heal
              [(gen/sleep seconds)]))))
